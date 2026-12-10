package resolver

import (
	"context"
	"fmt"
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// flatFanInOptions models a flat run where each of n producers emits one
// model and one parameter, consumed by one static artifact list and one
// static parameter list in the producers' order.
func flatFanInOptions(n int) common.Options {
	root := &apiv2.PipelineTask{TaskId: "root-id", Name: "root", Type: apiv2.PipelineTask_ROOT}
	tasks := []*apiv2.PipelineTask{root}
	artifactItems := make([]*pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec, 0, n)
	parameterItems := make([]*pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec, 0, n)
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("producer-%d", i)
		tasks = append(tasks, &apiv2.PipelineTask{
			TaskId:       name + "-id",
			Name:         name,
			ParentTaskId: util.StringPointer(root.GetTaskId()),
			Type:         apiv2.PipelineTask_RUNTIME,
			State:        apiv2.PipelineTask_SUCCEEDED,
			Outputs: &apiv2.PipelineTask_InputOutputs{
				Artifacts: []*apiv2.PipelineTask_InputOutputs_IOArtifact{{
					ArtifactKey: "model",
					Type:        apiv2.IOType_OUTPUT,
					Artifacts:   []*apiv2.Artifact{{ArtifactId: name + "-model", Type: apiv2.Artifact_Model}},
					Producer:    &apiv2.IOProducer{TaskName: name},
				}},
				Parameters: []*apiv2.PipelineTask_InputOutputs_IOParameter{{
					ParameterKey: "Output",
					Type:         apiv2.IOType_OUTPUT,
					Value:        structpb.NewNumberValue(float64(i)),
					Producer:     &apiv2.IOProducer{TaskName: name},
				}},
			},
		})
		artifactItems = append(artifactItems, &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec{
			Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListItemSpec_TaskOutputArtifact{
				TaskOutputArtifact: &pipelinespec.TaskInputsSpec_InputArtifactSpec_TaskOutputArtifactSpec{
					ProducerTask: name, OutputArtifactKey: "model",
				},
			},
		})
		parameterItems = append(parameterItems, &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec{
			Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListItemSpec_TaskOutputParameter{
				TaskOutputParameter: &pipelinespec.TaskInputsSpec_InputParameterSpec_TaskOutputParameterSpec{
					ProducerTask: name, OutputParameterKey: "Output",
				},
			},
		})
	}
	return common.Options{
		Run:            &apiv2.Run{RunId: "run", Tasks: tasks},
		ParentTask:     root,
		IterationIndex: -1,
		Task: &pipelinespec.PipelineTaskSpec{
			Inputs: &pipelinespec.TaskInputsSpec{
				Artifacts: map[string]*pipelinespec.TaskInputsSpec_InputArtifactSpec{
					"models": {Kind: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactList{
						ArtifactList: &pipelinespec.TaskInputsSpec_InputArtifactSpec_ArtifactListSpec{Items: artifactItems},
					}},
				},
				Parameters: map[string]*pipelinespec.TaskInputsSpec_InputParameterSpec{
					"values": {Kind: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterList{
						ParameterList: &pipelinespec.TaskInputsSpec_InputParameterSpec_ParameterListSpec{Items: parameterItems},
					}},
				},
			},
		},
		Component: &pipelinespec.ComponentSpec{
			InputDefinitions: &pipelinespec.ComponentInputsSpec{
				Artifacts: map[string]*pipelinespec.ComponentInputsSpec_ArtifactSpec{
					"models": {IsArtifactList: true},
				},
				Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
					"values": {ParameterType: pipelinespec.ParameterType_LIST},
				},
			},
		},
	}
}

func TestResolveStaticLists_AllocationsGrowLinearly(t *testing.T) {
	const size = 100
	for name, resolve := range map[string]func(common.Options) error{
		"artifacts": func(opts common.Options) error {
			artifacts, err := resolveArtifacts(opts)
			if err == nil && len(artifacts[0].ArtifactIO.GetArtifacts()) != len(opts.Run.GetTasks())-1 {
				err = fmt.Errorf("resolved %d artifacts", len(artifacts[0].ArtifactIO.GetArtifacts()))
			}
			return err
		},
		"parameters": func(opts common.Options) error {
			parameters, err := resolveParameters(opts)
			if err == nil && len(parameters[0].ParameterIO.GetValue().GetListValue().GetValues()) != len(opts.Run.GetTasks())-1 {
				err = fmt.Errorf("resolved %d values", len(parameters[0].ParameterIO.GetValue().GetListValue().GetValues()))
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			allocs := func(n int) float64 {
				opts := flatFanInOptions(n)
				require.NoError(t, resolve(opts))
				return testing.AllocsPerRun(5, func() {
					if err := resolve(opts); err != nil {
						t.Fatal(err)
					}
				})
			}
			single, double := allocs(size), allocs(2*size)
			assert.Less(t, double/single, 3.0,
				"doubling the list from %d to %d members grew allocations from %.0f to %.0f", size, 2*size, single, double)
		})
	}
}

func BenchmarkResolveStaticLists(b *testing.B) {
	for _, size := range []int{250, 500, 1000} {
		opts := flatFanInOptions(size)
		b.Run(fmt.Sprintf("artifacts-%d", size), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := resolveArtifacts(opts); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("parameters-%d", size), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := resolveParameters(opts); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestResolveInputs_AllowsEmptyParameterIterator(t *testing.T) {
	opts := common.Options{
		ParentTask: &apiv2.PipelineTask{
			TaskId: "parent-task",
			Inputs: &apiv2.PipelineTask_InputOutputs{},
		},
		Task: &pipelinespec.PipelineTaskSpec{
			Iterator: &pipelinespec.PipelineTaskSpec_ParameterIterator{
				ParameterIterator: &pipelinespec.ParameterIteratorSpec{
					ItemInput: "item",
					Items: &pipelinespec.ParameterIteratorSpec_ItemsSpec{
						Kind: &pipelinespec.ParameterIteratorSpec_ItemsSpec_Raw{
							Raw: "[]",
						},
					},
				},
			},
		},
		Component: &pipelinespec.ComponentSpec{},
	}

	inputs, iterationCount, err := ResolveInputs(context.Background(), opts)
	require.NoError(t, err)
	require.NotNil(t, inputs)
	require.NotNil(t, iterationCount)
	assert.Equal(t, 0, *iterationCount)
}
