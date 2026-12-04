package resolver

import (
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveArtifactComponentInputParameter_UsesMatchingIteration(t *testing.T) {
	opts := common.Options{
		IterationIndex: 1,
		Task: &pipelinespec.PipelineTaskSpec{
			Iterator: &pipelinespec.PipelineTaskSpec_ArtifactIterator{
				ArtifactIterator: &pipelinespec.ArtifactIteratorSpec{
					ItemInput: "pipelinechannel--loop-item",
				},
			},
		},
	}
	artifactSpec := &pipelinespec.TaskInputsSpec_InputArtifactSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ComponentInputArtifact{
			ComponentInputArtifact: "pipelinechannel--loop-item",
		},
	}
	inputArtifacts := []*apiv2.PipelineTask_InputOutputs_IOArtifact{
		{
			ArtifactKey: "pipelinechannel--loop-item",
			Artifacts:   []*apiv2.Artifact{{ArtifactId: "artifact-0"}},
			Producer: &apiv2.IOProducer{
				TaskName:  "loop-task",
				Iteration: util.Int64Pointer(0),
			},
		},
		{
			ArtifactKey: "pipelinechannel--loop-item",
			Artifacts:   []*apiv2.Artifact{{ArtifactId: "artifact-1"}},
			Producer: &apiv2.IOProducer{
				TaskName:  "loop-task",
				Iteration: util.Int64Pointer(1),
			},
		},
	}

	resolved, err := resolveArtifactComponentInputParameter(opts, artifactSpec, inputArtifacts)
	require.NoError(t, err)
	require.NotNil(t, resolved)
	require.Len(t, resolved.GetArtifacts(), 1)
	assert.Equal(t, "artifact-1", resolved.GetArtifacts()[0].GetArtifactId())
}

func TestResolveArtifactComponentInputParameter_CollectsAllMatchingArtifacts(t *testing.T) {
	opts := common.Options{}
	artifactSpec := &pipelinespec.TaskInputsSpec_InputArtifactSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ComponentInputArtifact{
			ComponentInputArtifact: "model_list",
		},
	}
	inputArtifacts := []*apiv2.PipelineTask_InputOutputs_IOArtifact{
		{
			ArtifactKey: "model_list",
			Artifacts:   []*apiv2.Artifact{{ArtifactId: "artifact-1"}},
			Type:        apiv2.IOType_COMPONENT_INPUT,
			Producer:    &apiv2.IOProducer{TaskName: "producer"},
		},
		{
			ArtifactKey: "model_list",
			Artifacts:   []*apiv2.Artifact{{ArtifactId: "artifact-2"}},
			Type:        apiv2.IOType_COMPONENT_INPUT,
			Producer:    &apiv2.IOProducer{TaskName: "producer"},
		},
	}

	resolved, err := resolveArtifactComponentInputParameter(opts, artifactSpec, inputArtifacts)
	require.NoError(t, err)
	require.NotNil(t, resolved)
	require.Len(t, resolved.GetArtifacts(), 2)
	assert.Equal(t, "artifact-1", resolved.GetArtifacts()[0].GetArtifactId())
	assert.Equal(t, "artifact-2", resolved.GetArtifacts()[1].GetArtifactId())
}

func TestResolveArtifacts_SkipsMissingOptionalComponentInput(t *testing.T) {
	opts := common.Options{
		ParentTask: &apiv2.PipelineTask{
			TaskId: "parent-task",
			Inputs: &apiv2.PipelineTask_InputOutputs{},
		},
		Task: &pipelinespec.PipelineTaskSpec{
			Inputs: &pipelinespec.TaskInputsSpec{
				Artifacts: map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
					"dataset": {
						Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ComponentInputArtifact{
							ComponentInputArtifact: "dataset",
						},
					},
				},
			},
		},
		Component: &pipelinespec.ComponentSpec{
			InputDefinitions: &pipelinespec.ComponentInputsSpec{
				Artifacts: map[string]*pipelinespec.ComponentInputsSpec_ArtifactSpec{
					"dataset": {IsOptional: true},
				},
			},
		},
	}

	artifacts, err := resolveArtifacts(opts)
	require.NoError(t, err)
	assert.Empty(t, artifacts)
}

func TestResolveTaskOutputArtifact_EmptyLoopProducesEmptyCollection(t *testing.T) {
	parentTaskID := "dag-parent"
	parentTask := &apiv2.PipelineTask{TaskId: parentTaskID, Name: "dag"}
	producerTask := &apiv2.PipelineTask{
		TaskId:       "loop-task",
		Name:         "loop",
		ParentTaskId: util.StringPointer(parentTaskID),
		Type:         apiv2.PipelineTask_LOOP,
		TypeAttributes: &apiv2.PipelineTask_TypeAttributes{
			IterationCount: util.Int64Pointer(0),
		},
	}
	opts := common.Options{
		ParentTask:     parentTask,
		Run:            &apiv2.Run{Tasks: []*apiv2.PipelineTask{producerTask}},
		IterationIndex: -1,
	}

	binding, err := resolveTaskOutputArtifact(opts, &pipelinespec.TaskInputsSpec_InputArtifactSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifact{
			TaskOutputArtifact: &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifactSpec{
				ProducerTask:      "loop",
				OutputArtifactKey: "models",
			},
		},
	}, newRunIndex(opts.Run))
	require.NoError(t, err)
	require.NotNil(t, binding.io)
	assert.Equal(t, apiv2.IOType_COLLECTED_INPUTS, binding.ioType)
	assert.Equal(t, apiv2.IOType_COLLECTED_INPUTS, binding.io.GetType())
	assert.Empty(t, binding.io.GetArtifacts())
}

func TestResolveTaskOutputArtifact_CollectionBoundary(t *testing.T) {
	for _, taskType := range []apiv2.PipelineTask_TaskType{apiv2.PipelineTask_RUNTIME, apiv2.PipelineTask_LOOP} {
		t.Run(taskType.String(), func(t *testing.T) {
			parent := &apiv2.PipelineTask{TaskId: "outer", Name: "outer", Type: apiv2.PipelineTask_LOOP}
			producer := &apiv2.PipelineTask{
				TaskId: "producer", Name: "produce", Type: taskType,
				ParentTaskId:   util.StringPointer("outer"),
				TypeAttributes: &apiv2.PipelineTask_TypeAttributes{IterationIndex: util.Int64Pointer(0)},
				Outputs:        &apiv2.PipelineTask_InputOutputs{Artifacts: []*apiv2.PipelineTask_InputOutputs_IOArtifact{iteratorArtifact("result", 0, "artifact")}},
			}
			run := &apiv2.Run{Tasks: []*apiv2.PipelineTask{producer}}
			binding, err := resolveInputArtifact(common.Options{
				ParentTask: parent, IterationIndex: 0, Run: run,
			}, "input", &pipelinespec.TaskInputsSpec_InputArtifactSpec{
				Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifact{
					TaskOutputArtifact: &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifactSpec{ProducerTask: "produce", OutputArtifactKey: "result"},
				},
			}, nil, newRunIndex(run))
			require.NoError(t, err)
			require.Len(t, binding.io.GetArtifacts(), 1)
			assert.Equal(t, "artifact", binding.io.GetArtifacts()[0].GetArtifactId())
			if taskType == apiv2.PipelineTask_LOOP {
				assert.Equal(t, apiv2.IOType_COLLECTED_INPUTS, binding.ioType)
			} else {
				assert.Equal(t, apiv2.IOType_TASK_OUTPUT_INPUT, binding.ioType)
			}
		})
	}
}

func TestFindArtifactByProducerKeyInList_WrapsSingletonIteratorOutput(t *testing.T) {
	resolved, _, err := findArtifactByProducerKeyInList(
		"result",
		"producer",
		[]*apiv2.PipelineTask_InputOutputs_IOArtifact{
			iteratorArtifact("result", 0, "artifact-1"),
		},
		true,
		newRunIndex(nil),
	)

	require.NoError(t, err)
	require.NotNil(t, resolved)
	assert.Equal(t, apiv2.IOType_COLLECTED_INPUTS, resolved.GetType())
	require.Len(t, resolved.GetArtifacts(), 1)
	assert.Equal(t, "artifact-1", resolved.GetArtifacts()[0].GetArtifactId())
}

func TestFindArtifactByProducerKeyInList_OrdersIteratorOutputs(t *testing.T) {
	resolved, _, err := findArtifactByProducerKeyInList(
		"result",
		"producer",
		[]*apiv2.PipelineTask_InputOutputs_IOArtifact{
			iteratorArtifact("result", 2, "artifact-2"),
			iteratorArtifact("result", 0, "artifact-0"),
			iteratorArtifact("result", 1, "artifact-1"),
		},
		true,
		newRunIndex(nil),
	)

	require.NoError(t, err)
	require.NotNil(t, resolved)
	assert.Equal(t, apiv2.IOType_COLLECTED_INPUTS, resolved.GetType())
	require.Len(t, resolved.GetArtifacts(), 3)
	assert.Equal(t, "artifact-0", resolved.GetArtifacts()[0].GetArtifactId())
	assert.Equal(t, "artifact-1", resolved.GetArtifacts()[1].GetArtifactId())
	assert.Equal(t, "artifact-2", resolved.GetArtifacts()[2].GetArtifactId())
}

func TestResolveArtifacts_StaticCollectionPreservesOrderAndDuplicates(t *testing.T) {
	inputArtifact := func(key, artifactID, producer string) *apiv2.PipelineTask_InputOutputs_IOArtifact {
		return &apiv2.PipelineTask_InputOutputs_IOArtifact{
			ArtifactKey: key,
			Type:        apiv2.IOType_TASK_OUTPUT_INPUT,
			Artifacts:   []*apiv2.Artifact{{ArtifactId: artifactID}},
			Producer:    &apiv2.IOProducer{TaskName: producer},
		}
	}
	item := func(key string) *pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec {
		return &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec{
			Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec_ComponentInputArtifact{
				ComponentInputArtifact: key,
			},
		}
	}

	opts := common.Options{
		ParentTask: &apiv2.PipelineTask{
			Inputs: &apiv2.PipelineTask_InputOutputs{
				Artifacts: []*apiv2.PipelineTask_InputOutputs_IOArtifact{
					inputArtifact("first", "artifact-a", "producer-a"),
					inputArtifact("second", "artifact-b", "producer-b"),
				},
			},
		},
		Task: &pipelinespec.PipelineTaskSpec{
			Inputs: &pipelinespec.TaskInputsSpec{
				Artifacts: map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
					"models": {
						Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactList{
							ArtifactList: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListSpec{
								Items: []*pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec{
									item("first"),
									item("second"),
									item("first"),
								},
							},
						},
					},
				},
			},
		},
		Component: &pipelinespec.ComponentSpec{
			InputDefinitions: &pipelinespec.ComponentInputsSpec{
				Artifacts: map[string]*pipelinespec.ComponentInputsSpec_ArtifactSpec{
					"models": {IsArtifactList: true},
				},
			},
		},
	}

	artifacts, err := resolveArtifacts(opts)
	require.NoError(t, err)
	require.Len(t, artifacts, 1)
	assert.Equal(t, []string{"artifact-a", "artifact-b", "artifact-a"}, []string{
		artifacts[0].ArtifactIO.GetArtifacts()[0].GetArtifactId(),
		artifacts[0].ArtifactIO.GetArtifacts()[1].GetArtifactId(),
		artifacts[0].ArtifactIO.GetArtifacts()[2].GetArtifactId(),
	})
	require.Len(t, artifacts[0].ArtifactProducers, 3)
	assert.Equal(t, []string{"producer-a", "producer-b", "producer-a"}, []string{
		artifacts[0].ArtifactProducers[0].GetTaskName(),
		artifacts[0].ArtifactProducers[1].GetTaskName(),
		artifacts[0].ArtifactProducers[2].GetTaskName(),
	})
	assert.Equal(t, []int{0, 1, 2}, artifacts[0].MemberIndexes)
}

func iteratorArtifact(
	key string,
	iteration int64,
	artifactID string,
) *apiv2.PipelineTask_InputOutputs_IOArtifact {
	return &apiv2.PipelineTask_InputOutputs_IOArtifact{
		ArtifactKey: key,
		Type:        apiv2.IOType_ITERATOR_OUTPUT,
		Artifacts:   []*apiv2.Artifact{{ArtifactId: artifactID}},
		Producer: &apiv2.IOProducer{
			TaskName:  "producer",
			Iteration: util.Int64Pointer(iteration),
		},
	}
}

func staticListOptions(parentArtifacts []*apiv2.PipelineTask_InputOutputs_IOArtifact, spec *pipelinespec.TaskInputsSpec_InputArtifactSpec) common.Options {
	return common.Options{
		Run: &apiv2.Run{RunId: "run"},
		ParentTask: &apiv2.PipelineTask{
			TaskId: "parent",
			Inputs: &apiv2.PipelineTask_InputOutputs{Artifacts: parentArtifacts},
		},
		Task: &pipelinespec.PipelineTaskSpec{
			Inputs: &pipelinespec.TaskInputsSpec{
				Artifacts: map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{"models": spec},
			},
		},
		Component: &pipelinespec.ComponentSpec{
			InputDefinitions: &pipelinespec.ComponentInputsSpec{
				Artifacts: map[string]*pipelinespec.ComponentInputsSpec_ArtifactSpec{
					"models": {IsArtifactList: true},
				},
			},
		},
	}
}

func componentInputListSpec(keys ...string) *pipelinespec.TaskInputsSpec_InputArtifactSpec {
	items := make([]*pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec, 0, len(keys))
	for _, key := range keys {
		items = append(items, &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec{
			Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec_ComponentInputArtifact{
				ComponentInputArtifact: key,
			},
		})
	}
	return &pipelinespec.TaskInputsSpec_InputArtifactSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactList{
			ArtifactList: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListSpec{Items: items},
		},
	}
}

func TestResolveArtifacts_StaticCollectionGroupsMetricsMembers(t *testing.T) {
	metric := func(id string) *apiv2.Artifact {
		return &apiv2.Artifact{ArtifactId: id, Type: apiv2.Artifact_Metric}
	}
	parentArtifacts := []*apiv2.PipelineTask_InputOutputs_IOArtifact{
		{
			ArtifactKey: "metrics-a",
			Artifacts:   []*apiv2.Artifact{metric("accuracy-a"), metric("loss-a")},
			Producer:    &apiv2.IOProducer{TaskName: "producer-a"},
		},
		{
			ArtifactKey: "metrics-b",
			Artifacts:   []*apiv2.Artifact{metric("accuracy-b")},
			Producer:    &apiv2.IOProducer{TaskName: "producer-b"},
		},
		{
			ArtifactKey: "models",
			Artifacts:   []*apiv2.Artifact{{ArtifactId: "model-a"}, {ArtifactId: "model-b"}},
			Producer:    &apiv2.IOProducer{TaskName: "producer-c"},
		},
	}

	opts := staticListOptions(parentArtifacts, componentInputListSpec("metrics-a", "metrics-b"))
	artifacts, err := resolveArtifacts(opts)
	require.NoError(t, err)
	require.Len(t, artifacts, 1)
	assert.Len(t, artifacts[0].ArtifactIO.GetArtifacts(), 3)
	assert.Equal(t, []int{0, 0, 1}, artifacts[0].MemberIndexes)
	assert.Equal(t, "producer-a", artifacts[0].ArtifactProducers[1].GetTaskName())

	opts = staticListOptions(parentArtifacts, componentInputListSpec("models"))
	_, err = resolveArtifacts(opts)
	require.ErrorContains(t, err, "expected one scalar artifact, got 2")
}

// forwardedListFixture models root -> outer (static list) -> inner (forwards
// "models" as "inner_models") -> consume, with producers train and train-2.
type forwardedListFixture struct {
	scopePath util.ScopePath
	run       *apiv2.Run
	inner     *apiv2.PipelineTask
	consume   *pipelinespec.PipelineTaskSpec
}

func newForwardedListFixture(t *testing.T, outerModels *pipelinespec.TaskInputsSpec_InputArtifactSpec) forwardedListFixture {
	t.Helper()
	componentInput := func(key string) *pipelinespec.TaskInputsSpec_InputArtifactSpec {
		return &pipelinespec.TaskInputsSpec_InputArtifactSpec{
			Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ComponentInputArtifact{ComponentInputArtifact: key},
		}
	}
	dagTask := func(component, inputKey string, input *pipelinespec.TaskInputsSpec_InputArtifactSpec) *pipelinespec.PipelineTaskSpec {
		return &pipelinespec.PipelineTaskSpec{
			ComponentRef: &pipelinespec.ComponentRef{Name: component},
			Inputs: &pipelinespec.TaskInputsSpec{
				Artifacts: map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{inputKey: input},
			},
		}
	}
	dag := func(tasks map[string]*pipelinespec.PipelineTaskSpec) *pipelinespec.ComponentSpec {
		return &pipelinespec.ComponentSpec{
			Implementation: &pipelinespec.ComponentSpec_Dag{Dag: &pipelinespec.DagSpec{Tasks: tasks}},
		}
	}
	consume := dagTask("comp-consume", "xs", componentInput("inner_models"))
	producerSpec := func() *pipelinespec.PipelineTaskSpec {
		return &pipelinespec.PipelineTaskSpec{ComponentRef: &pipelinespec.ComponentRef{Name: "comp-consume"}}
	}
	spec := &pipelinespec.PipelineSpec{
		Root: dag(map[string]*pipelinespec.PipelineTaskSpec{
			"outer":   dagTask("comp-outer", "models", outerModels),
			"train":   producerSpec(),
			"train-2": producerSpec(),
			"train-3": producerSpec(),
		}),
		Components: map[string]*pipelinespec.ComponentSpec{
			"comp-outer":   dag(map[string]*pipelinespec.PipelineTaskSpec{"inner": dagTask("comp-inner", "inner_models", componentInput("models"))}),
			"comp-inner":   dag(map[string]*pipelinespec.PipelineTaskSpec{"consume": consume}),
			"comp-consume": {},
		},
	}
	producer := func(name, artifactID string) *apiv2.PipelineTask {
		return &apiv2.PipelineTask{
			TaskId:       name + "-id",
			Name:         name,
			ParentTaskId: util.StringPointer("root-id"),
			Type:         apiv2.PipelineTask_RUNTIME,
			Outputs: &apiv2.PipelineTask_InputOutputs{
				Artifacts: []*apiv2.PipelineTask_InputOutputs_IOArtifact{{
					ArtifactKey: "model",
					Type:        apiv2.IOType_OUTPUT,
					Artifacts:   []*apiv2.Artifact{{ArtifactId: artifactID}},
					Producer:    &apiv2.IOProducer{TaskName: name},
				}},
			},
		}
	}
	// Hydrated nested DAG inputs carry one same-key entry per producer and lose list order.
	inner := &apiv2.PipelineTask{
		TaskId:       "inner-id",
		Name:         "inner",
		ParentTaskId: util.StringPointer("outer-id"),
		ScopePath:    "root.outer.inner",
		Type:         apiv2.PipelineTask_DAG,
		Inputs: &apiv2.PipelineTask_InputOutputs{
			Artifacts: []*apiv2.PipelineTask_InputOutputs_IOArtifact{
				{ArtifactKey: "inner_models", Type: apiv2.IOType_COMPONENT_INPUT, Artifacts: []*apiv2.Artifact{{ArtifactId: "artifact-b"}}, Producer: &apiv2.IOProducer{TaskName: "train-2"}},
				{ArtifactKey: "inner_models", Type: apiv2.IOType_COMPONENT_INPUT, Artifacts: []*apiv2.Artifact{{ArtifactId: "artifact-a"}}, Producer: &apiv2.IOProducer{TaskName: "train"}},
			},
		},
	}
	run := &apiv2.Run{Tasks: []*apiv2.PipelineTask{
		{TaskId: "root-id", Name: "root", ScopePath: "root", Type: apiv2.PipelineTask_ROOT},
		{TaskId: "outer-id", Name: "outer", ParentTaskId: util.StringPointer("root-id"), ScopePath: "root.outer", Type: apiv2.PipelineTask_DAG},
		inner,
		producer("train", "artifact-a"),
		producer("train-2", "artifact-b"),
	}}
	return forwardedListFixture{
		scopePath: util.NewScopePath(spec, nil),
		run:       run,
		inner:     inner,
		consume:   consume,
	}
}

func (f forwardedListFixture) resolve() ([]ArtifactMetadata, error) {
	return resolveArtifacts(common.Options{
		Run:            f.run,
		ParentTask:     f.inner,
		ScopePath:      f.scopePath,
		IterationIndex: -1,
		Task:           f.consume,
		Component: &pipelinespec.ComponentSpec{
			InputDefinitions: &pipelinespec.ComponentInputsSpec{
				Artifacts: map[string]*pipelinespec.ComponentInputsSpec_ArtifactSpec{"xs": {IsArtifactList: true}},
			},
		},
	})
}

func TestResolveArtifacts_ForwardedStaticCollectionUsesOuterSpecOrder(t *testing.T) {
	taskOutput := func(producer string) *pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec {
		return &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec{
			Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec_TaskOutputArtifact{
				TaskOutputArtifact: &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifactSpec{
					ProducerTask:      producer,
					OutputArtifactKey: "model",
				},
			},
		}
	}
	fixture := newForwardedListFixture(t, &pipelinespec.TaskInputsSpec_InputArtifactSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactList{
			ArtifactList: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListSpec{
				Items: []*pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec{
					taskOutput("train"), taskOutput("train-2"), taskOutput("train"),
				},
			},
		},
	})

	artifacts, err := fixture.resolve()
	require.NoError(t, err)
	require.Len(t, artifacts, 1)
	forwarded := artifacts[0]
	assert.Equal(t, "xs", forwarded.Key)
	assert.Equal(t, apiv2.IOType_COMPONENT_INPUT, forwarded.ArtifactIO.GetType())
	var ids, producers []string
	for index, artifact := range forwarded.ArtifactIO.GetArtifacts() {
		ids = append(ids, artifact.GetArtifactId())
		producers = append(producers, forwarded.ArtifactProducers[index].GetTaskName())
	}
	assert.Equal(t, []string{"artifact-a", "artifact-b", "artifact-a"}, ids)
	assert.Equal(t, []string{"train", "train-2", "train"}, producers)
	assert.Equal(t, []int{0, 1, 2}, forwarded.MemberIndexes)
}

func TestResolveArtifacts_ForwardedNonStaticCollectionFallsBack(t *testing.T) {
	// A list bound to a task output that is not a loop collection is read from the stored inputs.
	fixture := newForwardedListFixture(t, &pipelinespec.TaskInputsSpec_InputArtifactSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifact{
			TaskOutputArtifact: &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifactSpec{
				ProducerTask:      "train",
				OutputArtifactKey: "model",
			},
		},
	})

	artifacts, err := fixture.resolve()
	require.NoError(t, err)
	require.Len(t, artifacts, 1)
	assert.Nil(t, artifacts[0].MemberIndexes)
	assert.ElementsMatch(t, []string{"artifact-a", "artifact-b"}, []string{
		artifacts[0].ArtifactIO.GetArtifacts()[0].GetArtifactId(),
		artifacts[0].ArtifactIO.GetArtifacts()[1].GetArtifactId(),
	})
}

func TestResolveArtifacts_UpstreamFailureOmitsOptionalInputs(t *testing.T) {
	outputItem := func(producer string) *pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec {
		return &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec{
			Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec_TaskOutputArtifact{
				TaskOutputArtifact: &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifactSpec{
					ProducerTask: producer, OutputArtifactKey: "model",
				},
			},
		}
	}
	listOf := func(items ...*pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec) *pipelinespec.TaskInputsSpec_InputArtifactSpec {
		return &pipelinespec.TaskInputsSpec_InputArtifactSpec{
			Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactList{
				ArtifactList: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListSpec{Items: items},
			},
		}
	}
	scalar := &pipelinespec.TaskInputsSpec_InputArtifactSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifact{
			TaskOutputArtifact: outputItem("produce").GetTaskOutputArtifact(),
		},
	}
	list := listOf(outputItem("produce"))
	produced := func(name string) *apiv2.PipelineTask_InputOutputs {
		return &apiv2.PipelineTask_InputOutputs{Artifacts: []*apiv2.PipelineTask_InputOutputs_IOArtifact{{
			ArtifactKey: "model",
			Type:        apiv2.IOType_OUTPUT,
			Artifacts:   []*apiv2.Artifact{{ArtifactId: "produced"}},
			Producer:    &apiv2.IOProducer{TaskName: name},
		}}}
	}
	producer := func(state apiv2.PipelineTask_TaskState) []*apiv2.PipelineTask {
		return []*apiv2.PipelineTask{upstreamProducer("produce", state, nil)}
	}
	optional := &pipelinespec.ComponentInputsSpec_ArtifactSpec{IsOptional: true}
	optionalList := &pipelinespec.ComponentInputsSpec_ArtifactSpec{IsArtifactList: true, IsOptional: true}
	const notFound = "artifact with producer key model not found"

	tests := []struct {
		name                  string
		input                 *pipelinespec.TaskInputsSpec_InputArtifactSpec
		destination           *pipelinespec.ComponentInputsSpec_ArtifactSpec
		producers             []*apiv2.PipelineTask
		allUpstreamsCompleted bool
		wantResolved          bool
		wantErr               string
	}{
		{name: "optional scalar from failed producer", input: scalar, destination: optional, producers: producer(apiv2.PipelineTask_FAILED), allUpstreamsCompleted: true},
		{name: "optional scalar from skipped producer", input: scalar, destination: optional, producers: producer(apiv2.PipelineTask_SKIPPED), allUpstreamsCompleted: true},
		{name: "required scalar", input: scalar, destination: &pipelinespec.ComponentInputsSpec_ArtifactSpec{}, producers: producer(apiv2.PipelineTask_FAILED), allUpstreamsCompleted: true, wantErr: `upstream task "produce" did not produce output "model"`},
		{name: "failed producer with output", input: scalar, destination: optional, producers: []*apiv2.PipelineTask{upstreamProducer("produce", apiv2.PipelineTask_FAILED, produced("produce"))}, allUpstreamsCompleted: true, wantResolved: true},
		{name: "optional scalar from absent producer", input: scalar, destination: optional, allUpstreamsCompleted: true},
		{name: "optional scalar from running producer", input: scalar, destination: optional, producers: producer(apiv2.PipelineTask_RUNNING), allUpstreamsCompleted: true},
		{name: "optional scalar from running DAG with a failed child", input: scalar, destination: optional, producers: runningDAGWithFailedChild("produce"), allUpstreamsCompleted: true},
		{name: "required scalar from running producer", input: scalar, destination: &pipelinespec.ComponentInputsSpec_ArtifactSpec{}, producers: producer(apiv2.PipelineTask_RUNNING), allUpstreamsCompleted: true, wantErr: `upstream task "produce" did not produce output "model"`},
		{name: "succeeded producer without output", input: scalar, destination: optional, producers: producer(apiv2.PipelineTask_SUCCEEDED), allUpstreamsCompleted: true, wantErr: notFound},
		{name: "scalar for a task that requires upstream success", input: scalar, destination: optional, producers: producer(apiv2.PipelineTask_FAILED), wantErr: notFound},
		{name: "optional list", input: list, destination: optionalList, producers: producer(apiv2.PipelineTask_FAILED), allUpstreamsCompleted: true},
		{name: "required list", input: list, destination: &pipelinespec.ComponentInputsSpec_ArtifactSpec{IsArtifactList: true}, producers: producer(apiv2.PipelineTask_FAILED), allUpstreamsCompleted: true, wantErr: `upstream task "produce" did not produce output "model"`},
		{name: "optional list with a running producer", input: list, destination: optionalList, producers: producer(apiv2.PipelineTask_RUNNING), allUpstreamsCompleted: true},
		{name: "list for a task that requires upstream success", input: list, destination: optionalList, producers: producer(apiv2.PipelineTask_FAILED), wantErr: notFound},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root, run := upstreamRun(test.producers...)
			task := &pipelinespec.PipelineTaskSpec{
				Inputs: &pipelinespec.TaskInputsSpec{
					Artifacts: map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{"x": test.input},
				},
			}
			if test.allUpstreamsCompleted {
				ignoringUpstreamFailures(task)
			}
			artifacts, err := resolveArtifacts(common.Options{
				Run:            run,
				ParentTask:     root,
				IterationIndex: -1,
				Task:           task,
				Component: &pipelinespec.ComponentSpec{
					InputDefinitions: &pipelinespec.ComponentInputsSpec{
						Artifacts: map[string]*pipelinespec.ComponentInputsSpec_ArtifactSpec{"x": test.destination},
					},
				},
			})
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			if !test.wantResolved {
				assert.Empty(t, artifacts)
				return
			}
			require.Len(t, artifacts, 1)
			assert.Equal(t, "produced", artifacts[0].ArtifactIO.GetArtifacts()[0].GetArtifactId())
		})
	}
}

func TestResolveArtifacts_UpstreamFailureOmissionNeedsFinalUpstreamTasks(t *testing.T) {
	output := func(producer, key string) *pipelinespec.TaskInputsSpec_InputArtifactSpec {
		return &pipelinespec.TaskInputsSpec_InputArtifactSpec{
			Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifact{
				TaskOutputArtifact: &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifactSpec{
					ProducerTask: producer, OutputArtifactKey: key,
				},
			},
		}
	}
	listOf := func(producers ...string) *pipelinespec.TaskInputsSpec_InputArtifactSpec {
		items := make([]*pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec, 0, len(producers))
		for _, producer := range producers {
			items = append(items, &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec{
				Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec_TaskOutputArtifact{
					TaskOutputArtifact: output(producer, "model").GetTaskOutputArtifact(),
				},
			})
		}
		return &pipelinespec.TaskInputsSpec_InputArtifactSpec{
			Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactList{
				ArtifactList: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListSpec{Items: items},
			},
		}
	}
	succeeded := func(name string) *apiv2.PipelineTask {
		return upstreamProducer(name, apiv2.PipelineTask_SUCCEEDED, &apiv2.PipelineTask_InputOutputs{
			Artifacts: []*apiv2.PipelineTask_InputOutputs_IOArtifact{{
				ArtifactKey: "model", Type: apiv2.IOType_OUTPUT, Artifacts: []*apiv2.Artifact{{ArtifactId: name + "-model"}},
				Producer: &apiv2.IOProducer{TaskName: name},
			}},
		})
	}
	produce := func(state apiv2.PipelineTask_TaskState) *apiv2.PipelineTask {
		return upstreamProducer("produce", state, nil)
	}
	failed := produce(apiv2.PipelineTask_FAILED)
	// x is the input under test; y reads from a second upstream task.
	withOther := func(x *pipelinespec.TaskInputsSpec_InputArtifactSpec) map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec {
		return map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{"x": x, "y": output("other", "model")}
	}
	retry := func(policy pipelinespec.PipelineTaskSpec_RetryPolicy_Policy) *pipelinespec.PipelineTaskSpec_RetryPolicy {
		return &pipelinespec.PipelineTaskSpec_RetryPolicy{MaxRetryCount: 1, Policy: policy}
	}
	const notFound = "artifact with producer key model not found"

	tests := []struct {
		name           string
		inputs         map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec
		listInput      bool
		dependentTasks []string
		producers      []*apiv2.PipelineTask
		retry          *pipelinespec.PipelineTaskSpec_RetryPolicy
		// wantErr is empty when x is omitted.
		wantErr string
	}{
		{name: "producer is also the only dependent task", inputs: map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{"x": output("produce", "model")}, dependentTasks: []string{"produce"}, producers: []*apiv2.PipelineTask{failed}},
		{name: "second input from a succeeded upstream task", inputs: withOther(output("produce", "model")), producers: []*apiv2.PipelineTask{failed, succeeded("other")}},
		{name: "second dependent task succeeded", inputs: map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{"x": output("produce", "model")}, dependentTasks: []string{"produce", "other"}, producers: []*apiv2.PipelineTask{failed, succeeded("other")}},
		{name: "list item from a succeeded upstream task", inputs: map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{"x": listOf("other", "produce")}, listInput: true, producers: []*apiv2.PipelineTask{succeeded("other"), failed}},
		{name: "second upstream task running", inputs: map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{"x": output("produce", "model")}, dependentTasks: []string{"produce", "other"}, producers: []*apiv2.PipelineTask{failed, upstreamProducer("other", apiv2.PipelineTask_RUNNING, nil)}, wantErr: notFound},
		{name: "running list item producer", inputs: map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{"x": listOf("other", "produce")}, listInput: true, producers: []*apiv2.PipelineTask{succeeded("other"), produce(apiv2.PipelineTask_RUNNING)}, wantErr: notFound},
		{name: "failed producer with retries left", inputs: withOther(output("produce", "model")), producers: []*apiv2.PipelineTask{withExecutorAttempts(produce(apiv2.PipelineTask_FAILED), 1), succeeded("other")}, retry: retry(pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ON_FAILURE), wantErr: notFound},
		{name: "failed producer running its last retry", inputs: withOther(output("produce", "model")), producers: []*apiv2.PipelineTask{withExecutorAttempts(produce(apiv2.PipelineTask_FAILED), 2), succeeded("other")}, retry: retry(pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ON_FAILURE), wantErr: notFound},
		{name: "failed producer retrying only errors", inputs: withOther(output("produce", "model")), producers: []*apiv2.PipelineTask{produce(apiv2.PipelineTask_FAILED), succeeded("other")}, retry: retry(pipelinespec.PipelineTaskSpec_RetryPolicy_POLICY_ON_ERROR)},
		{name: "failed DAG with a running child", inputs: withOther(output("sub", "model")), producers: append(failedDAGWithRunningChild("sub"), succeeded("other")), wantErr: notFound},
		{name: "failed DAG whose children finished", inputs: withOther(output("sub", "model")), producers: append(failedDAG("sub", apiv2.PipelineTask_SKIPPED), succeeded("other"))},
		{name: "failed loop with a running iteration", inputs: withOther(output("loop", "pipelinechannel--score-model")), listInput: true, producers: append(failedLoopWithRunningIteration("loop"), succeeded("other")), wantErr: "pipelinechannel--score-model not found"},
		{name: "failed loop whose iterations finished", inputs: withOther(output("loop", "pipelinechannel--score-model")), listInput: true, producers: append(failedLoop("loop", apiv2.PipelineTask_FAILED, apiv2.PipelineTask_FAILED), succeeded("other"))},
		{name: "succeeded producer without output", inputs: withOther(output("produce", "model")), producers: []*apiv2.PipelineTask{produce(apiv2.PipelineTask_SUCCEEDED), succeeded("other")}, wantErr: notFound},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root, run := upstreamRun(test.producers...)
			root.ScopePath = "root"
			destinations := map[string]*pipelinespec.ComponentInputsSpec_ArtifactSpec{
				"x": {IsOptional: true, IsArtifactList: test.listInput},
				"y": {IsOptional: true},
			}
			task := ignoringUpstreamFailures(&pipelinespec.PipelineTaskSpec{
				DependentTasks: test.dependentTasks,
				Inputs:         &pipelinespec.TaskInputsSpec{Artifacts: test.inputs},
			})
			artifacts, err := resolveArtifacts(common.Options{
				Run:            run,
				ParentTask:     root,
				ScopePath:      upstreamScopePath(t, task, upstreamSiblings{produceRetry: test.retry}),
				IterationIndex: -1,
				Task:           task,
				Component: &pipelinespec.ComponentSpec{
					InputDefinitions: &pipelinespec.ComponentInputsSpec{Artifacts: destinations},
				},
			})
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			_, err = findArtifactByIOKey("x", artifacts)
			assert.Error(t, err, "x is omitted")
		})
	}
}

func TestResolveArtifacts_ForwardedListFromDAGIgnoringUpstreamFailures(t *testing.T) {
	taskOutput := func(producer string) *pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec {
		return &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec{
			Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec_TaskOutputArtifact{
				TaskOutputArtifact: &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifactSpec{
					ProducerTask: producer, OutputArtifactKey: "model",
				},
			},
		}
	}
	stateOf := func(state apiv2.PipelineTask_TaskState) *apiv2.PipelineTask_TaskState { return &state }
	onlyTrain3 := []string{"train-3", "train-3"}

	tests := []struct {
		name string
		// items are the producers of the outer DAG task's static list.
		items []string
		// train3 is the state of the train-3 producer; nil means it never ran.
		train3 *apiv2.PipelineTask_TaskState
		// train is the state of the train producer, which produced its model.
		train                 apiv2.PipelineTask_TaskState
		allUpstreamsCompleted bool
		optional              bool
		wantErrIs             error
		wantErr               string
	}{
		{name: "optional input after a failed producer", items: onlyTrain3, train3: stateOf(apiv2.PipelineTask_FAILED), allUpstreamsCompleted: true, optional: true},
		{name: "optional input after a skipped producer", items: onlyTrain3, train3: stateOf(apiv2.PipelineTask_SKIPPED), allUpstreamsCompleted: true, optional: true},
		{name: "required input after a failed producer", items: onlyTrain3, train3: stateOf(apiv2.PipelineTask_FAILED), allUpstreamsCompleted: true, wantErrIs: ErrResolvedArtifactNull},
		{name: "DAG with another upstream task running", items: []string{"train", "train-3"}, train3: stateOf(apiv2.PipelineTask_FAILED), train: apiv2.PipelineTask_RUNNING, allUpstreamsCompleted: true, optional: true, wantErr: "artifact with producer key model not found"},
		{name: "DAG whose upstream tasks finished", items: []string{"train", "train-3"}, train3: stateOf(apiv2.PipelineTask_FAILED), train: apiv2.PipelineTask_SUCCEEDED, allUpstreamsCompleted: true, optional: true},
		{name: "DAG that requires upstream success", items: onlyTrain3, train3: stateOf(apiv2.PipelineTask_FAILED), optional: true, wantErr: "artifact with producer key model not found"},
		{name: "optional input after a running producer", items: onlyTrain3, train3: stateOf(apiv2.PipelineTask_RUNNING), allUpstreamsCompleted: true, optional: true},
		{name: "optional input after an absent producer", items: onlyTrain3, allUpstreamsCompleted: true, optional: true},
		{name: "succeeded producer without output", items: onlyTrain3, train3: stateOf(apiv2.PipelineTask_SUCCEEDED), allUpstreamsCompleted: true, optional: true, wantErr: "artifact with producer key model not found"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			items := make([]*pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec, 0, len(test.items))
			for _, producer := range test.items {
				items = append(items, taskOutput(producer))
			}
			fixture := newForwardedListFixture(t, &pipelinespec.TaskInputsSpec_InputArtifactSpec{
				Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactList{
					ArtifactList: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListSpec{Items: items},
				},
			})
			if test.train3 != nil {
				fixture.run.Tasks = append(fixture.run.Tasks, upstreamProducer("train-3", *test.train3, nil))
			}
			findRunTask(fixture.run.Tasks, "train-id").State = test.train
			// Without train-3's model the outer DAG task stored no models input.
			fixture.inner.Inputs.Artifacts = nil
			if test.allUpstreamsCompleted {
				ignoringUpstreamFailures(fixture.scopePath.GetPipelineSpec().GetRoot().GetDag().GetTasks()["outer"])
			}
			artifacts, err := resolveArtifacts(common.Options{
				Run:            fixture.run,
				ParentTask:     fixture.inner,
				ScopePath:      fixture.scopePath,
				IterationIndex: -1,
				Task:           fixture.consume,
				Component: &pipelinespec.ComponentSpec{
					InputDefinitions: &pipelinespec.ComponentInputsSpec{
						Artifacts: map[string]*pipelinespec.ComponentInputsSpec_ArtifactSpec{
							"xs": {IsArtifactList: true, IsOptional: test.optional},
						},
					},
				},
			})
			switch {
			case test.wantErrIs != nil:
				require.ErrorIs(t, err, test.wantErrIs)
			case test.wantErr != "":
				require.ErrorContains(t, err, test.wantErr)
			default:
				require.NoError(t, err)
				assert.Empty(t, artifacts)
			}
		})
	}
}

func TestResolveArtifacts_StaticCollectionRejectsCollectedItem(t *testing.T) {
	metric := func(id string) *apiv2.Artifact {
		return &apiv2.Artifact{ArtifactId: id, Type: apiv2.Artifact_Metric}
	}
	loop := &apiv2.PipelineTask{
		TaskId:       "loop-id",
		Name:         "loop",
		ParentTaskId: util.StringPointer("parent"),
		Type:         apiv2.PipelineTask_LOOP,
		State:        apiv2.PipelineTask_SUCCEEDED,
		Outputs: &apiv2.PipelineTask_InputOutputs{Artifacts: []*apiv2.PipelineTask_InputOutputs_IOArtifact{
			{ArtifactKey: "metrics", Type: apiv2.IOType_ITERATOR_OUTPUT, Artifacts: []*apiv2.Artifact{metric("accuracy-0")},
				Producer: &apiv2.IOProducer{TaskName: "score", Iteration: util.Int64Pointer(0)}},
			{ArtifactKey: "metrics", Type: apiv2.IOType_ITERATOR_OUTPUT, Artifacts: []*apiv2.Artifact{metric("accuracy-1")},
				Producer: &apiv2.IOProducer{TaskName: "score", Iteration: util.Int64Pointer(1)}},
		}},
	}
	opts := staticListOptions(nil, &pipelinespec.TaskInputsSpec_InputArtifactSpec{
		Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactList{
			ArtifactList: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListSpec{
				Items: []*pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec{{
					Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec_TaskOutputArtifact{
						TaskOutputArtifact: &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifactSpec{
							ProducerTask: "loop", OutputArtifactKey: "metrics",
						},
					},
				}},
			},
		},
	})
	opts.IterationIndex = -1
	opts.Run.Tasks = []*apiv2.PipelineTask{loop}

	_, err := resolveArtifacts(opts)
	require.ErrorContains(t, err, "got a collection of several loop iterations")
}
