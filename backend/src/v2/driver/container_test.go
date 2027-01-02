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
	"context"
	"encoding/json"
	"fmt"
	"testing"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	argologging "github.com/argoproj/argo-workflows/v4/util/logging"
	argocommon "github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiV2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient/kfpapi"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/common"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/resolver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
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

func TestContainer_PodSpecPatchPreservesLiteralTemplates(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/cache_test.yaml")
	require.NoError(t, tc.Push("create-dataset"))
	opts := tc.setupContainerOptions(tc.RootTask, tc.GetLast().GetTaskSpec(), nil)
	const greeting = `Hello "{{workflow.name}}" from {{{city}}}`
	opts.Container.Command = []string{"echo"}
	opts.Container.Args = []string{"{{$}}", greeting}
	opts.Container.Env = []*pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_EnvVar{
		{Name: "GREETING", Value: greeting},
	}

	execution, err := Container(t.Context(), opts, tc.ClientManager)
	require.NoError(t, err)

	// Even a known Argo variable should reach the launcher as literal text.
	tmpl, err := argocommon.ProcessArgs(argologging.TestContext(t.Context()),
		&wfv1.Template{PodSpecPatch: execution.PodSpecPatch}, &wfv1.Arguments{},
		argocommon.Parameters{"workflow.name": "test-run"}, argocommon.Parameters{},
		false, "test", nil)
	require.NoError(t, err)

	base := []byte(`{"serviceAccountName":"pipeline-runner"}`)
	merged, err := strategicpatch.StrategicMergePatch(base, []byte(tmpl.PodSpecPatch), corev1.PodSpec{})
	require.NoError(t, err)
	var pod corev1.PodSpec
	require.NoError(t, json.Unmarshal(merged, &pod))
	require.Equal(t, "pipeline-runner", pod.ServiceAccountName)
	require.Len(t, pod.Containers, 1)
	require.Equal(t, []string{"echo", "{{$}}", greeting}, pod.Containers[0].Args)
	require.Contains(t, pod.Containers[0].Env, corev1.EnvVar{Name: "GREETING", Value: greeting})
	require.NotContains(t, execution.PodSpecPatch, "{{")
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

// resolutionFixture resolves a task's inputs into an ExecutorInput the way the
// container and DAG drivers do, against a hand-built pipeline spec and run.
type resolutionFixture struct {
	spec  *pipelinespec.PipelineSpec
	tasks []*apiV2.PipelineTask
}

// newResolutionFixture returns a fixture whose run holds only the root task.
func newResolutionFixture(rootTasks map[string]*pipelinespec.PipelineTaskSpec, components map[string]*pipelinespec.ComponentSpec) *resolutionFixture {
	return &resolutionFixture{
		spec: &pipelinespec.PipelineSpec{Root: fixtureComponent(rootTasks, nil), Components: components},
		tasks: []*apiV2.PipelineTask{{
			TaskId: "root-id", Name: "root", ScopePath: "root", Type: apiV2.PipelineTask_ROOT,
		}},
	}
}

// root returns the run's root task.
func (f *resolutionFixture) root() *apiV2.PipelineTask {
	return f.tasks[0]
}

// addTask records a succeeded run task under parent. scope is the dot path of
// DAG tasks whose inputs later tasks resolve against.
func (f *resolutionFixture) addTask(name string, taskType apiV2.PipelineTask_TaskType, parent *apiV2.PipelineTask, scope string) *apiV2.PipelineTask {
	task := &apiV2.PipelineTask{
		TaskId:       fmt.Sprintf("%s-%d", name, len(f.tasks)),
		Name:         name,
		Type:         taskType,
		State:        apiV2.PipelineTask_SUCCEEDED,
		ScopePath:    scope,
		ParentTaskId: util.StringPointer(parent.GetTaskId()),
		Inputs:       &apiV2.PipelineTask_InputOutputs{},
		Outputs:      &apiV2.PipelineTask_InputOutputs{},
	}
	f.tasks = append(f.tasks, task)
	return task
}

// resolve resolves the inputs of the task at dot path scope, run under parent.
func (f *resolutionFixture) resolve(t *testing.T, parent *apiV2.PipelineTask, scope string, iteration int) (*resolver.InputMetadata, *int) {
	t.Helper()
	scopePath, err := util.NewScopePath(f.spec, nil).WithDotNotation(scope)
	require.NoError(t, err)
	inputs, count, err := resolver.ResolveInputs(context.Background(), common.Options{
		Run:            &apiV2.Run{RunId: "run", Tasks: f.tasks},
		ParentTask:     parent,
		ScopePath:      scopePath,
		IterationIndex: iteration,
		Task:           scopePath.GetLast().GetTaskSpec(),
		Component:      scopePath.GetLast().GetComponentSpec(),
	})
	require.NoError(t, err)
	return inputs, count
}

// executorInput resolves the task at scope and converts its inputs to an
// ExecutorInput.
func (f *resolutionFixture) executorInput(t *testing.T, parent *apiV2.PipelineTask, scope string, iteration int) *pipelinespec.ExecutorInput {
	t.Helper()
	inputs, _ := f.resolve(t, parent, scope, iteration)
	executorInput, err := pipelineTaskInputsToExecutorInputs(inputs)
	require.NoError(t, err)
	return executorInput
}

// addLoopTask records the loop task that resolving scope under parent creates,
// with its resolved inputs, and returns it with the iteration count.
func (f *resolutionFixture) addLoopTask(t *testing.T, name string, parent *apiV2.PipelineTask, scope string) (*apiV2.PipelineTask, int, []resolver.ArtifactMetadata) {
	t.Helper()
	inputs, count := f.resolve(t, parent, scope, -1)
	require.NotNil(t, count)
	loop := f.addTask(name, apiV2.PipelineTask_LOOP, parent, scope)
	for _, artifact := range inputs.Artifacts {
		loop.Inputs.Artifacts = append(loop.Inputs.Artifacts, artifact.ArtifactIO)
	}
	return loop, *count, inputs.Artifacts
}

// addArtifactOutput records artifacts under key in task's outputs, as an
// iteration output when iteration is set.
func addArtifactOutput(task *apiV2.PipelineTask, key string, iteration *int64, artifacts ...*apiV2.Artifact) {
	ioType := apiV2.IOType_OUTPUT
	if iteration != nil {
		ioType = apiV2.IOType_ITERATOR_OUTPUT
	}
	task.Outputs.Artifacts = append(task.Outputs.Artifacts, &apiV2.PipelineTask_InputOutputs_IOArtifact{
		ArtifactKey: key,
		Type:        ioType,
		Artifacts:   artifacts,
		Producer:    &apiV2.IOProducer{TaskName: task.GetName(), Iteration: iteration},
	})
}

// fixtureComponent returns a component with the given DAG tasks, or a leaf
// component when tasks is nil, and artifact inputs keyed to whether each is a list.
func fixtureComponent(tasks map[string]*pipelinespec.PipelineTaskSpec, artifactInputs map[string]bool) *pipelinespec.ComponentSpec {
	definitions := make(map[string]*pipelinespec.ComponentInputsSpec_ArtifactSpec, len(artifactInputs))
	for key, isList := range artifactInputs {
		definitions[key] = &pipelinespec.ComponentInputsSpec_ArtifactSpec{IsArtifactList: isList}
	}
	component := &pipelinespec.ComponentSpec{
		InputDefinitions: &pipelinespec.ComponentInputsSpec{Artifacts: definitions},
	}
	if tasks != nil {
		component.Implementation = &pipelinespec.ComponentSpec_Dag{Dag: &pipelinespec.DagSpec{Tasks: tasks}}
	}
	return component
}

// fixtureTask returns a task of component with the given artifact inputs.
func fixtureTask(component string, artifacts map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec) *pipelinespec.PipelineTaskSpec {
	return &pipelinespec.PipelineTaskSpec{
		ComponentRef: &pipelinespec.ComponentRef{Name: component},
		Inputs:       &pipelinespec.TaskInputsSpec{Artifacts: artifacts},
	}
}

// fixtureLoopTask returns a task that iterates over its items input.
func fixtureLoopTask(component, items, itemInput string, itemsSpec *pipelinespec.TaskInputsSpec_InputArtifactSpec) *pipelinespec.PipelineTaskSpec {
	task := fixtureTask(component, map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{items: itemsSpec})
	task.Iterator = &pipelinespec.PipelineTaskSpec_ArtifactIterator{
		ArtifactIterator: &pipelinespec.ArtifactIteratorSpec{
			ItemInput: itemInput,
			Items:     &pipelinespec.ArtifactIteratorSpec_ItemsSpec{InputArtifact: items},
		},
	}
	return task
}

// fromComponentInput binds an artifact to the parent's input key.
func fromComponentInput(key string) *pipelinespec.TaskInputsSpec_InputArtifactSpec {
	return &pipelinespec.TaskInputsSpec_InputArtifactSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ComponentInputArtifact{ComponentInputArtifact: key},
	}
}

// fromTaskOutput binds an artifact to a sibling task's output.
func fromTaskOutput(producer, key string) *pipelinespec.TaskInputsSpec_InputArtifactSpec {
	return &pipelinespec.TaskInputsSpec_InputArtifactSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifact{
			TaskOutputArtifact: &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifactSpec{
				ProducerTask: producer, OutputArtifactKey: key,
			},
		},
	}
}

// staticArtifactList binds an artifact list to the given scalar bindings.
func staticArtifactList(items ...*pipelinespec.TaskInputsSpec_InputArtifactSpec) *pipelinespec.TaskInputsSpec_InputArtifactSpec {
	listItems := make([]*pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec, 0, len(items))
	for _, item := range items {
		listItem := &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec{}
		if item.GetComponentInputArtifact() != "" {
			listItem.Kind = &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec_ComponentInputArtifact{
				ComponentInputArtifact: item.GetComponentInputArtifact(),
			}
		} else {
			listItem.Kind = &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec_TaskOutputArtifact{
				TaskOutputArtifact: item.GetTaskOutputArtifact(),
			}
		}
		listItems = append(listItems, listItem)
	}
	return &pipelinespec.TaskInputsSpec_InputArtifactSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactList{
			ArtifactList: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListSpec{Items: listItems},
		},
	}
}

// fixtureMetric returns one logged metric of a Metrics output.
func fixtureMetric(id, name string, value float64) *apiV2.Artifact {
	return &apiV2.Artifact{
		ArtifactId:  id,
		Name:        name,
		Type:        apiV2.Artifact_Metric,
		NumberValue: &value,
		Metadata:    map[string]*structpb.Value{name: structpb.NewNumberValue(value)},
	}
}

// fixtureModel returns a model artifact stored under its ID.
func fixtureModel(id string) *apiV2.Artifact {
	return &apiV2.Artifact{ArtifactId: id, Name: id, Type: apiV2.Artifact_Model, Uri: util.StringPointer("s3://bucket/" + id)}
}

// metricValues returns each runtime artifact's metric values in list order.
func metricValues(list *pipelinespec.ArtifactList) []map[string]float64 {
	values := make([]map[string]float64, 0, len(list.GetArtifacts()))
	for _, artifact := range list.GetArtifacts() {
		metrics := map[string]float64{}
		for key, value := range artifact.GetMetadata().GetFields() {
			metrics[key] = value.GetNumberValue()
		}
		values = append(values, metrics)
	}
	return values
}

// workspaceFlags returns whether each runtime artifact is marked as in the
// workspace.
func workspaceFlags(list *pipelinespec.ArtifactList) []bool {
	flags := make([]bool, 0, len(list.GetArtifacts()))
	for _, artifact := range list.GetArtifacts() {
		flags = append(flags, artifact.GetMetadata().GetFields()[common.WorkspaceMetadataField].GetBoolValue())
	}
	return flags
}

func TestArtifactIteratorDeliversWholeMetricsMembers(t *testing.T) {
	memberA := map[string]float64{"accuracy": 0.9, "loss": 0.1}
	memberB := map[string]float64{"accuracy": 0.8}
	consumeComponents := map[string]*pipelinespec.ComponentSpec{
		"comp-for-loop": fixtureComponent(
			map[string]*pipelinespec.PipelineTaskSpec{
				"consume": fixtureTask("comp-consume", map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
					"metrics": fromComponentInput("item"),
				}),
			},
			map[string]bool{"pipelinechannel--metrics": true, "item": false},
		),
		"comp-consume": fixtureComponent(nil, map[string]bool{"metrics": false}),
	}
	addProducers := func(f *resolutionFixture) {
		addArtifactOutput(f.addTask("metrics-a", apiV2.PipelineTask_RUNTIME, f.root(), ""), "metrics", nil,
			fixtureMetric("accuracy-a", "accuracy", 0.9), fixtureMetric("loss-a", "loss", 0.1))
		addArtifactOutput(f.addTask("metrics-b", apiV2.PipelineTask_RUNTIME, f.root(), ""), "metrics", nil,
			fixtureMetric("accuracy-b", "accuracy", 0.8))
	}
	listABA := staticArtifactList(
		fromTaskOutput("metrics-a", "metrics"), fromTaskOutput("metrics-b", "metrics"), fromTaskOutput("metrics-a", "metrics"))

	tests := []struct {
		name    string
		fixture func() (*resolutionFixture, *apiV2.PipelineTask, string)
	}{
		{
			name: "static list",
			fixture: func() (*resolutionFixture, *apiV2.PipelineTask, string) {
				f := newResolutionFixture(map[string]*pipelinespec.PipelineTaskSpec{
					"for-loop": fixtureLoopTask("comp-for-loop", "pipelinechannel--metrics", "item", listABA),
				}, consumeComponents)
				addProducers(f)
				return f, f.root(), "root.for-loop"
			},
		},
		{
			name: "static list forwarded through two nested DAGs",
			fixture: func() (*resolutionFixture, *apiV2.PipelineTask, string) {
				components := map[string]*pipelinespec.ComponentSpec{
					"comp-outer": fixtureComponent(map[string]*pipelinespec.PipelineTaskSpec{
						"inner": fixtureTask("comp-inner", map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
							"metrics": fromComponentInput("metrics"),
						}),
					}, map[string]bool{"metrics": true}),
					"comp-inner": fixtureComponent(map[string]*pipelinespec.PipelineTaskSpec{
						"for-loop": fixtureLoopTask("comp-for-loop", "pipelinechannel--metrics", "item", fromComponentInput("metrics")),
					}, map[string]bool{"metrics": true}),
				}
				for name, component := range consumeComponents {
					components[name] = component
				}
				f := newResolutionFixture(map[string]*pipelinespec.PipelineTaskSpec{
					"outer": fixtureTask("comp-outer", map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{"metrics": listABA}),
				}, components)
				addProducers(f)
				outer := f.addTask("outer", apiV2.PipelineTask_DAG, f.root(), "root.outer")
				inner := f.addTask("inner", apiV2.PipelineTask_DAG, outer, "root.outer.inner")
				return f, inner, "root.outer.inner.for-loop"
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f, parent, scope := test.fixture()
			loop, count, inputs := f.addLoopTask(t, "for-loop", parent, scope)
			require.Equal(t, 3, count)

			for iteration, want := range []map[string]float64{memberA, memberB, memberA} {
				metrics := f.executorInput(t, loop, scope+".consume", iteration).GetInputs().GetArtifacts()["metrics"]
				assert.Equal(t, []map[string]float64{want}, metricValues(metrics), "iteration %d", iteration)
			}

			// Repeated members keep distinct input links, one per iteration.
			mockAPI := kfpapi.NewMockAPI()
			mockAPI.AddRun(&apiV2.Run{RunId: "run"})
			for _, id := range []string{"accuracy-a", "loss-a", "accuracy-b"} {
				_, err := mockAPI.CreateArtifact(context.Background(), &apiV2.CreateArtifactRequest{
					Artifact: &apiV2.Artifact{ArtifactId: id, Name: id, Type: apiV2.Artifact_Metric},
				})
				require.NoError(t, err)
			}
			loopTask, err := mockAPI.CreateTask(context.Background(), &apiV2.CreateTaskRequest{
				Task: &apiV2.PipelineTask{Name: "for-loop", RunId: "run", Type: apiV2.PipelineTask_LOOP},
			})
			require.NoError(t, err)
			err = handleInputTaskArtifactsCreation(context.Background(), common.Options{Run: &apiV2.Run{RunId: "run"}}, inputs, loopTask, mockAPI)
			require.NoError(t, err)
			links, err := mockAPI.ListArtifactTasks(context.Background(), &apiV2.ListArtifactTasksRequest{})
			require.NoError(t, err)
			var itemLinks []string
			for _, link := range links.GetArtifactTasks() {
				if link.GetType() == apiV2.IOType_ITERATOR_INPUT {
					itemLinks = append(itemLinks, fmt.Sprintf("%s@%d", link.GetArtifactId(), link.GetProducer().GetIteration()))
				}
			}
			assert.ElementsMatch(t, []string{
				"accuracy-a@0", "loss-a@0", "accuracy-b@1", "accuracy-a@2", "loss-a@2",
			}, itemLinks)
		})
	}
}

func TestWorkspaceResidencyFollowsImportedArtifacts(t *testing.T) {
	f := newResolutionFixture(
		map[string]*pipelinespec.PipelineTaskSpec{
			"consume": fixtureTask("comp-consume", map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
				"model": fromTaskOutput("importer", "artifact"),
			}),
			"dag": fixtureTask("comp-dag", map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
				"model": fromTaskOutput("importer", "artifact"),
			}),
			"for-loop": fixtureLoopTask("comp-for-loop", "pipelinechannel--models", "item", staticArtifactList(
				fromTaskOutput("train", "model"), fromTaskOutput("importer", "artifact"),
			)),
			"collect": fixtureTask("comp-collect", map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
				"models": fromTaskOutput("import-loop", "pipelinechannel--importer-artifact"),
			}),
			"loop-dag": fixtureTask("comp-loop-dag", map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
				"models": staticArtifactList(fromTaskOutput("train", "model"), fromTaskOutput("importer", "artifact")),
			}),
		},
		map[string]*pipelinespec.ComponentSpec{
			"comp-loop-dag": fixtureComponent(map[string]*pipelinespec.PipelineTaskSpec{
				"for-loop": fixtureLoopTask("comp-for-loop", "pipelinechannel--models", "item", fromComponentInput("models")),
			}, map[string]bool{"models": true}),
			"comp-dag": fixtureComponent(map[string]*pipelinespec.PipelineTaskSpec{
				"consume": fixtureTask("comp-consume", map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
					"model":  fromComponentInput("model"),
					"models": staticArtifactList(fromComponentInput("model"), fromComponentInput("model")),
				}),
			}, map[string]bool{"model": false}),
			"comp-for-loop": fixtureComponent(map[string]*pipelinespec.PipelineTaskSpec{
				"consume": fixtureTask("comp-consume", map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
					"model": fromComponentInput("item"),
				}),
			}, map[string]bool{"pipelinechannel--models": true, "item": false}),
			"comp-consume": fixtureComponent(nil, map[string]bool{"model": false, "models": true}),
			"comp-collect": fixtureComponent(nil, map[string]bool{"models": true}),
		},
	)
	workspaceImporter := func(parent *apiV2.PipelineTask, iteration *int64, artifactID string) {
		importer := f.addTask("importer", apiV2.PipelineTask_IMPORTER, parent, "")
		importer.TypeAttributes = &apiV2.PipelineTask_TypeAttributes{
			DownloadToWorkspace: util.BoolPointer(true),
			IterationIndex:      iteration,
		}
		addArtifactOutput(importer, "artifact", iteration, fixtureModel(artifactID))
	}
	workspaceImporter(f.root(), nil, "imported")
	addArtifactOutput(f.addTask("train", apiV2.PipelineTask_RUNTIME, f.root(), ""), "model", nil, fixtureModel("trained"))
	dag := f.addTask("dag", apiV2.PipelineTask_DAG, f.root(), "root.dag")
	dag.Inputs.Artifacts = []*apiV2.PipelineTask_InputOutputs_IOArtifact{{
		ArtifactKey: "model",
		Type:        apiV2.IOType_TASK_OUTPUT_INPUT,
		Artifacts:   []*apiV2.Artifact{fixtureModel("imported")},
		Producer:    &apiV2.IOProducer{TaskName: "importer"},
	}}
	importLoop := f.addTask("import-loop", apiV2.PipelineTask_LOOP, f.root(), "root.import-loop")
	for iteration, artifactID := range []string{"imported-0", "imported-1"} {
		workspaceImporter(importLoop, util.Int64Pointer(int64(iteration)), artifactID)
		addArtifactOutput(importLoop, "pipelinechannel--importer-artifact", util.Int64Pointer(int64(iteration)), fixtureModel(artifactID))
	}

	t.Run("importer output", func(t *testing.T) {
		executorInput := f.executorInput(t, f.root(), "root.consume", -1)
		assert.Equal(t, []bool{true}, workspaceFlags(executorInput.GetInputs().GetArtifacts()["model"]))
	})
	t.Run("component input and list built from it in a nested DAG", func(t *testing.T) {
		executorInput := f.executorInput(t, dag, "root.dag.consume", -1)
		assert.Equal(t, []bool{true}, workspaceFlags(executorInput.GetInputs().GetArtifacts()["model"]))
		assert.Equal(t, []bool{true, true}, workspaceFlags(executorInput.GetInputs().GetArtifacts()["models"]))
		assert.True(t, NeedsWorkspaceMount(executorInput))
	})
	for name, loopScope := range map[string]string{
		"iterated list":                         "root.for-loop",
		"list forwarded into a nested DAG loop": "root.loop-dag.for-loop",
	} {
		t.Run(name, func(t *testing.T) {
			parent := f.root()
			if loopScope == "root.loop-dag.for-loop" {
				parent = f.addTask("loop-dag", apiV2.PipelineTask_DAG, f.root(), "root.loop-dag")
			}
			loop, count, _ := f.addLoopTask(t, "for-loop", parent, loopScope)
			require.Equal(t, 2, count)
			for iteration, want := range []bool{false, true} {
				executorInput := f.executorInput(t, loop, loopScope+".consume", iteration)
				assert.Equal(t, []bool{want}, workspaceFlags(executorInput.GetInputs().GetArtifacts()["model"]), "iteration %d", iteration)
				assert.Equal(t, want, NeedsWorkspaceMount(executorInput), "iteration %d", iteration)
			}
		})
	}
	t.Run("collected outputs", func(t *testing.T) {
		executorInput := f.executorInput(t, f.root(), "root.collect", -1)
		assert.Equal(t, []bool{true, true}, workspaceFlags(executorInput.GetInputs().GetArtifacts()["models"]))
	})
}

func TestCollectedMetricsKeepOneArtifactPerIteration(t *testing.T) {
	const collectedKey = "pipelinechannel--score-metrics"
	f := newResolutionFixture(
		map[string]*pipelinespec.PipelineTaskSpec{
			"summarize": fixtureTask("comp-summarize", map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
				"metrics": fromTaskOutput("for-loop", collectedKey),
			}),
			"nested": fixtureTask("comp-nested", map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
				"metrics": fromTaskOutput("for-loop", collectedKey),
			}),
			"iterate": fixtureLoopTask("comp-iterate", "pipelinechannel--metrics", "item", fromTaskOutput("for-loop", collectedKey)),
			"summarize-dag-output": fixtureTask("comp-summarize", map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
				"metrics": fromTaskOutput("scores", "metrics"),
			}),
			"nested-empty": fixtureTask("comp-nested", map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
				"metrics": fromTaskOutput("empty-loop", collectedKey),
			}),
		},
		map[string]*pipelinespec.ComponentSpec{
			"comp-nested": fixtureComponent(map[string]*pipelinespec.PipelineTaskSpec{
				"summarize": fixtureTask("comp-summarize", map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
					"metrics": fromComponentInput("metrics"),
				}),
			}, map[string]bool{"metrics": true}),
			"comp-iterate": fixtureComponent(map[string]*pipelinespec.PipelineTaskSpec{
				"summarize": fixtureTask("comp-summarize", map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
					"metrics": fromComponentInput("item"),
				}),
			}, map[string]bool{"pipelinechannel--metrics": true, "item": false}),
			"comp-summarize": fixtureComponent(nil, map[string]bool{"metrics": true}),
		},
	)
	loop := f.addTask("for-loop", apiV2.PipelineTask_LOOP, f.root(), "root.for-loop")
	// A nested pipeline returning the collected metrics exports the same entries.
	scores := f.addTask("scores", apiV2.PipelineTask_DAG, f.root(), "root.scores")
	var want []map[string]float64
	var all []*apiV2.Artifact
	for iteration, accuracy := range []float64{0.7, 0.8, 0.9} {
		loss := 1 - accuracy
		metrics := []*apiV2.Artifact{
			fixtureMetric(fmt.Sprintf("accuracy-%d", iteration), "accuracy", accuracy),
			fixtureMetric(fmt.Sprintf("loss-%d", iteration), "loss", loss),
		}
		for task, key := range map[*apiV2.PipelineTask]string{loop: collectedKey, scores: "metrics"} {
			task.Outputs.Artifacts = append(task.Outputs.Artifacts, &apiV2.PipelineTask_InputOutputs_IOArtifact{
				ArtifactKey: key,
				Type:        apiV2.IOType_ITERATOR_OUTPUT,
				Artifacts:   metrics,
				Producer:    &apiV2.IOProducer{TaskName: "score", Iteration: util.Int64Pointer(int64(iteration))},
			})
		}
		want = append(want, map[string]float64{"accuracy": accuracy, "loss": loss})
		all = append(all, metrics...)
	}
	emptyLoop := f.addTask("empty-loop", apiV2.PipelineTask_LOOP, f.root(), "root.empty-loop")
	emptyLoop.TypeAttributes = &apiV2.PipelineTask_TypeAttributes{IterationCount: util.Int64Pointer(0)}
	// The API returns a DAG's stored collected input as one group.
	nested := f.addTask("nested", apiV2.PipelineTask_DAG, f.root(), "root.nested")
	nested.Inputs.Artifacts = []*apiV2.PipelineTask_InputOutputs_IOArtifact{{
		ArtifactKey: "metrics",
		Type:        apiV2.IOType_COLLECTED_INPUTS,
		Artifacts:   all,
		Producer:    &apiV2.IOProducer{TaskName: "for-loop"},
	}}

	t.Run("consumed after the loop", func(t *testing.T) {
		metrics := f.executorInput(t, f.root(), "root.summarize", -1).GetInputs().GetArtifacts()["metrics"]
		assert.Equal(t, want, metricValues(metrics))
	})
	t.Run("forwarded into a nested DAG", func(t *testing.T) {
		metrics := f.executorInput(t, nested, "root.nested.summarize", -1).GetInputs().GetArtifacts()["metrics"]
		assert.Equal(t, want, metricValues(metrics))
	})
	t.Run("exported by a nested DAG", func(t *testing.T) {
		metrics := f.executorInput(t, f.root(), "root.summarize-dag-output", -1).GetInputs().GetArtifacts()["metrics"]
		assert.Equal(t, want, metricValues(metrics))
	})
	t.Run("empty collection forwarded into a nested DAG", func(t *testing.T) {
		// The DAG task stores no links for an empty list.
		nestedEmpty := f.addTask("nested-empty", apiV2.PipelineTask_DAG, f.root(), "root.nested-empty")
		artifacts := f.executorInput(t, nestedEmpty, "root.nested-empty.summarize", -1).GetInputs().GetArtifacts()
		require.Contains(t, artifacts, "metrics")
		assert.Empty(t, artifacts["metrics"].GetArtifacts())
	})
	t.Run("iterated", func(t *testing.T) {
		iterate, count, _ := f.addLoopTask(t, "iterate", f.root(), "root.iterate")
		require.Equal(t, 3, count)
		for iteration := range want {
			metrics := f.executorInput(t, iterate, "root.iterate.summarize", iteration).GetInputs().GetArtifacts()["metrics"]
			assert.Equal(t, want[iteration:iteration+1], metricValues(metrics), "iteration %d", iteration)
		}
	})
}

func TestCollectedNestedLoopMetricsKeepEachInstance(t *testing.T) {
	const collectedKey = "pipelinechannel--score-metrics"
	f := newResolutionFixture(
		map[string]*pipelinespec.PipelineTaskSpec{
			"summarize": fixtureTask("comp-summarize", map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
				"metrics": fromTaskOutput("for-loop-2", collectedKey),
			}),
			"iterate": fixtureLoopTask("comp-iterate", "pipelinechannel--metrics", "item", fromTaskOutput("for-loop-2", collectedKey)),
		},
		map[string]*pipelinespec.ComponentSpec{
			"comp-iterate": fixtureComponent(map[string]*pipelinespec.PipelineTaskSpec{
				"summarize": fixtureTask("comp-summarize", map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
					"metrics": fromComponentInput("item"),
				}),
			}, map[string]bool{"pipelinechannel--metrics": true, "item": false}),
			"comp-summarize": fixtureComponent(nil, map[string]bool{"metrics": true}),
		},
	)
	// The outer loop stores one entry per inner iteration j with the records
	// of every outer iteration i, ordered by artifact ID, so the records of
	// one instance are not adjacent.
	outer := f.addTask("for-loop-2", apiV2.PipelineTask_LOOP, f.root(), "root.for-loop-2")
	accuracies := map[int64][]*apiV2.Artifact{}
	losses := map[int64][]*apiV2.Artifact{}
	var want []map[string]float64
	for i := int64(0); i < 2; i++ {
		inner := f.addTask("for-loop-4", apiV2.PipelineTask_LOOP, outer, "")
		inner.TypeAttributes = &apiV2.PipelineTask_TypeAttributes{IterationIndex: util.Int64Pointer(i)}
		for j := int64(0); j < 2; j++ {
			accuracy := float64(10*i + j)
			records := []*apiV2.Artifact{
				fixtureMetric(fmt.Sprintf("accuracy-%d-%d", i, j), "accuracy", accuracy),
				fixtureMetric(fmt.Sprintf("loss-%d-%d", i, j), "loss", 100-accuracy),
			}
			addArtifactOutput(f.addTask("score", apiV2.PipelineTask_RUNTIME, inner, ""), "metrics", util.Int64Pointer(j), records...)
			accuracies[j] = append(accuracies[j], records[0])
			losses[j] = append(losses[j], records[1])
		}
	}
	for j := int64(0); j < 2; j++ {
		addArtifactOutput(outer, collectedKey, util.Int64Pointer(j), append(accuracies[j], losses[j]...)...)
		for i := int64(0); i < 2; i++ {
			want = append(want, map[string]float64{"accuracy": float64(10*i + j), "loss": float64(100 - 10*i - j)})
		}
	}

	t.Run("consumed after the loops", func(t *testing.T) {
		metrics := f.executorInput(t, f.root(), "root.summarize", -1).GetInputs().GetArtifacts()["metrics"]
		assert.Equal(t, want, metricValues(metrics))
	})
	t.Run("iterated", func(t *testing.T) {
		iterate, count, _ := f.addLoopTask(t, "iterate", f.root(), "root.iterate")
		require.Equal(t, len(want), count)
		for iteration := range want {
			metrics := f.executorInput(t, iterate, "root.iterate.summarize", iteration).GetInputs().GetArtifacts()["metrics"]
			assert.Equal(t, want[iteration:iteration+1], metricValues(metrics), "iteration %d", iteration)
		}
	})
}

func TestIterationProducerLeavesSharedProducersUnchanged(t *testing.T) {
	ctx := context.Background()
	consume := func(binding *pipelinespec.TaskInputsSpec_InputArtifactSpec) *pipelinespec.PipelineTaskSpec {
		return fixtureTask("comp-consume", map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
			"model":  binding,
			"models": staticArtifactList(binding),
		})
	}
	f := newResolutionFixture(
		map[string]*pipelinespec.PipelineTaskSpec{"for-loop": fixtureTask("comp-for-loop", nil)},
		map[string]*pipelinespec.ComponentSpec{
			"comp-for-loop": fixtureComponent(map[string]*pipelinespec.PipelineTaskSpec{
				"consume-loop-input": consume(fromComponentInput("pipelinechannel--train-model")),
				"consume-dag-output": consume(fromTaskOutput("nested", "model")),
			}, map[string]bool{"pipelinechannel--train-model": false}),
			"comp-consume": fixtureComponent(nil, map[string]bool{"model": false, "models": true}),
		},
	)
	loop := f.addTask("for-loop", apiV2.PipelineTask_LOOP, f.root(), "root.for-loop")
	loop.Inputs.Artifacts = []*apiV2.PipelineTask_InputOutputs_IOArtifact{{
		ArtifactKey: "pipelinechannel--train-model",
		Type:        apiV2.IOType_TASK_OUTPUT_INPUT,
		Artifacts:   []*apiV2.Artifact{fixtureModel("trained")},
		Producer:    &apiV2.IOProducer{TaskName: "train"},
	}}
	// A nested pipeline in the iteration exports its child's output without an iteration.
	nested := f.addTask("nested", apiV2.PipelineTask_DAG, loop, "")
	nested.TypeAttributes = &apiV2.PipelineTask_TypeAttributes{IterationIndex: util.Int64Pointer(1)}
	addArtifactOutput(nested, "model", nil, fixtureModel("nested-model"))

	for consumer, stored := range map[string]*apiV2.IOProducer{
		"consume-loop-input": loop.Inputs.Artifacts[0].Producer,
		"consume-dag-output": nested.Outputs.Artifacts[0].Producer,
	} {
		t.Run(consumer, func(t *testing.T) {
			inputs, _ := f.resolve(t, loop, "root.for-loop."+consumer, 1)

			mockAPI := kfpapi.NewMockAPI()
			mockAPI.AddRun(&apiV2.Run{RunId: "run"})
			task, err := mockAPI.CreateTask(ctx, &apiV2.CreateTaskRequest{
				Task: &apiV2.PipelineTask{Name: consumer, RunId: "run", Type: apiV2.PipelineTask_RUNTIME},
			})
			require.NoError(t, err)
			require.NoError(t, handleInputTaskArtifactsCreation(ctx, common.Options{Run: &apiV2.Run{RunId: "run"}}, inputs.Artifacts, task, mockAPI))
			links, err := mockAPI.ListArtifactTasks(ctx, &apiV2.ListArtifactTasksRequest{})
			require.NoError(t, err)
			recorded := map[string]*apiV2.IOProducer{}
			for _, link := range links.GetArtifactTasks() {
				recorded[link.GetKey()] = link.GetProducer()
			}

			require.Contains(t, recorded, "model")
			require.Contains(t, recorded, "models")
			assert.Equal(t, util.Int64Pointer(1), recorded["model"].Iteration, "the scalar input is recorded in the iteration")
			assert.Nil(t, recorded["models"].Iteration, "the list member keeps its producer")
			assert.Nil(t, stored.Iteration, "the run's stored producer is unchanged")
		})
	}
}

func TestContainer_InterpolatesPipelineChannelsInConstantInputs(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{
		ParameterValues: map[string]*structpb.Value{"name": structpb.NewStringValue("world")},
	}, "../../../../test_data/sdk_compiled_pipelines/valid/essential/pipeline_with_params_containing_format.yaml")

	printOp, _ := tc.RunContainerDriver("print-op", tc.RootTask, nil, false)
	require.Equal(t, "Hello world", printOp.ExecutorInput.GetInputs().GetParameterValues()["text"].GetStringValue())
	outputPath := printOp.ExecutorInput.GetOutputs().GetParameters()["Output"].GetOutputFile()
	tc.RunLauncher(printOp, map[string][]byte{
		"/tmp/kfp_outputs/output_metadata.json": []byte("{}"),
		outputPath:                              []byte("Hello world"),
	}, true)

	printOp2, _ := tc.RunContainerDriver("print-op-2", tc.RootTask, nil, true)
	require.Equal(t, "Hello world, again.", printOp2.ExecutorInput.GetInputs().GetParameterValues()["text"].GetStringValue())
}
