// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package driver

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

const costLimitMessage = "exceeded the evaluation cost limit"

// expensiveCondition nests three comprehensions over a 100-element literal
// list (about a million iterations), so it needs no task inputs.
func expensiveCondition() string {
	items := make([]string, 100)
	for i := range items {
		items[i] = strconv.Itoa(i)
	}
	list := "[" + strings.Join(items, ", ") + "]"
	return list + ".exists(a, " + list + ".exists(b, " + list + ".exists(c, a + b + c < 0)))"
}

func findTask(t *testing.T, tc *TestContext, name string) *apiv2.PipelineTask {
	t.Helper()
	fullView := apiv2.GetRunRequest_FULL
	run, err := tc.ClientManager.KFPAPIClient().GetRun(context.Background(), &apiv2.GetRunRequest{
		RunId: tc.Run.GetRunId(),
		View:  &fullView,
	})
	require.NoError(t, err)
	var found []*apiv2.PipelineTask
	for _, task := range run.GetTasks() {
		if task.GetName() == name {
			found = append(found, task)
		}
	}
	require.Len(t, found, 1, "expected exactly one %q task", name)
	return found[0]
}

func requireCostLimitFailure(t *testing.T, task *apiv2.PipelineTask) {
	t.Helper()
	assert.Equal(t, apiv2.PipelineTask_FAILED, task.GetState(), "an over-budget condition must fail the task, not skip it")
	assert.NotNil(t, task.GetEndTime())
	assert.Contains(t, task.GetStatusMetadata().GetMessage(), costLimitMessage)
	assert.Contains(t, task.GetStatusMetadata().GetMessage(), "trigger condition")
}

func TestContainer_ConditionOverCostLimitFailsTask(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/cache_test.yaml")
	require.NoError(t, tc.Push("create-dataset"))
	defer func() {
		_, ok := tc.Pop()
		require.True(t, ok)
	}()

	taskSpec := tc.GetLast().GetTaskSpec()
	kubernetesExecutorConfig, err := util.LoadKubernetesExecutorConfig(tc.GetLast().GetComponentSpec(), tc.PlatformSpec)
	require.NoError(t, err)
	opts := tc.setupContainerOptions(tc.RootTask, taskSpec, kubernetesExecutorConfig)
	opts.Task = proto.Clone(taskSpec).(*pipelinespec.PipelineTaskSpec)
	opts.Task.TriggerPolicy = &pipelinespec.PipelineTaskSpec_TriggerPolicy{Condition: expensiveCondition()}

	execution, err := Container(context.Background(), opts, tc.ClientManager)
	require.Error(t, err)
	assert.Contains(t, err.Error(), costLimitMessage)
	if execution != nil {
		assert.Nil(t, execution.Condition, "an over-budget condition must not be reported as true or false")
	}

	requireCostLimitFailure(t, findTask(t, tc, "create-dataset"))
}

func TestDAG_ConditionOverCostLimitFailsTask(t *testing.T) {
	tc := NewTestContextWithRootExecuted(t, &pipelinespec.PipelineJob_RuntimeConfig{}, "test_data/nested_naming_conflicts.yaml")
	require.NoError(t, tc.Push("pipeline-b"))
	defer tc.ExitDag()

	taskSpec := proto.Clone(tc.GetLast().GetTaskSpec()).(*pipelinespec.PipelineTaskSpec)
	taskSpec.Inputs = &pipelinespec.TaskInputsSpec{}
	taskSpec.TriggerPolicy = &pipelinespec.PipelineTaskSpec_TriggerPolicy{Condition: expensiveCondition()}
	opts := tc.setupDagOptions(tc.RootTask, taskSpec, nil)

	execution, err := DAG(context.Background(), opts, tc.ClientManager)
	require.Error(t, err)
	assert.Contains(t, err.Error(), costLimitMessage)
	if execution != nil {
		assert.Nil(t, execution.Condition, "an over-budget condition must not be reported as true or false")
	}

	requireCostLimitFailure(t, findTask(t, tc, "pipeline-b"))
}
