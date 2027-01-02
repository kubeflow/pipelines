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
	resolved, memberIndexes, err := findArtifactByProducerKeyInList(
		"result",
		"producer",
		[]*apiv2.PipelineTask_InputOutputs_IOArtifact{
			iteratorArtifact("result", 0, "artifact-1"),
		},
		true,
	)

	require.NoError(t, err)
	require.NotNil(t, resolved)
	assert.Equal(t, apiv2.IOType_COLLECTED_INPUTS, resolved.GetType())
	require.Len(t, resolved.GetArtifacts(), 1)
	assert.Equal(t, "artifact-1", resolved.GetArtifacts()[0].GetArtifactId())
	assert.Equal(t, []int{0}, memberIndexes)
}

func TestFindArtifactByProducerKeyInList_OrdersIteratorOutputs(t *testing.T) {
	resolved, memberIndexes, err := findArtifactByProducerKeyInList(
		"result",
		"producer",
		[]*apiv2.PipelineTask_InputOutputs_IOArtifact{
			iteratorArtifact("result", 2, "artifact-2"),
			iteratorArtifact("result", 0, "artifact-0"),
			iteratorArtifact("result", 1, "artifact-1"),
		},
		true,
	)

	require.NoError(t, err)
	require.NotNil(t, resolved)
	assert.Equal(t, apiv2.IOType_COLLECTED_INPUTS, resolved.GetType())
	require.Len(t, resolved.GetArtifacts(), 3)
	assert.Equal(t, "artifact-0", resolved.GetArtifacts()[0].GetArtifactId())
	assert.Equal(t, "artifact-1", resolved.GetArtifacts()[1].GetArtifactId())
	assert.Equal(t, "artifact-2", resolved.GetArtifacts()[2].GetArtifactId())
	assert.Equal(t, []int{0, 1, 2}, memberIndexes)
}

func TestFindArtifactByProducerKeyInList_GroupsMultiMetricIteratorOutputs(t *testing.T) {
	metric := func(id string) *apiv2.Artifact {
		return &apiv2.Artifact{ArtifactId: id, Type: apiv2.Artifact_Metric}
	}
	resolved, memberIndexes, err := findArtifactByProducerKeyInList(
		"metrics",
		"loop",
		[]*apiv2.PipelineTask_InputOutputs_IOArtifact{
			{
				ArtifactKey: "metrics",
				Type:        apiv2.IOType_ITERATOR_OUTPUT,
				Artifacts:   []*apiv2.Artifact{metric("acc-1")},
				Producer:    &apiv2.IOProducer{TaskName: "train", Iteration: util.Int64Pointer(1)},
			},
			{
				ArtifactKey: "metrics",
				Type:        apiv2.IOType_ITERATOR_OUTPUT,
				Artifacts:   []*apiv2.Artifact{metric("acc-0"), metric("loss-0")},
				Producer:    &apiv2.IOProducer{TaskName: "train", Iteration: util.Int64Pointer(0)},
			},
		},
		true,
	)

	require.NoError(t, err)
	require.NotNil(t, resolved)
	assert.Equal(t, apiv2.IOType_COLLECTED_INPUTS, resolved.GetType())
	assert.Equal(t, []int{0, 0, 1}, memberIndexes)
	require.Len(t, resolved.GetArtifacts(), 3)
	assert.Equal(t, "acc-0", resolved.GetArtifacts()[0].GetArtifactId())
	assert.Equal(t, "loss-0", resolved.GetArtifacts()[1].GetArtifactId())
	assert.Equal(t, "acc-1", resolved.GetArtifacts()[2].GetArtifactId())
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
	require.ErrorContains(t, err, "got a collection of loop iterations")
}
