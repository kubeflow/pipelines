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

package argocompiler_test

import (
	"testing"

	wfapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/apiserver/config/proxy"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/compiler/argocompiler"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
	"sigs.k8s.io/yaml"
)

const importerDependsExplicitAndImplicitIR = `
components:
  comp-consume:
    executorLabel: exec-consume
    inputDefinitions:
      artifacts:
        dataset:
          artifactType:
            schemaTitle: system.Dataset
            schemaVersion: 0.0.1
  comp-importer-explicit:
    executorLabel: exec-importer-explicit
    inputDefinitions:
      parameters:
        uri:
          parameterType: STRING
    outputDefinitions:
      artifacts:
        artifact:
          artifactType:
            schemaTitle: system.Dataset
            schemaVersion: 0.0.1
  comp-importer-mixed:
    executorLabel: exec-importer-mixed
    inputDefinitions:
      parameters:
        uri:
          parameterType: STRING
    outputDefinitions:
      artifacts:
        artifact:
          artifactType:
            schemaTitle: system.Dataset
            schemaVersion: 0.0.1
  comp-produce-a:
    executorLabel: exec-produce
    outputDefinitions:
      parameters:
        Output:
          parameterType: STRING
  comp-produce-b:
    executorLabel: exec-produce
deploymentSpec:
  executors:
    exec-consume:
      container:
        args:
        - '{{$.inputs.artifacts[''dataset''].path}}'
        command:
        - echo
        image: busybox
    exec-importer-explicit:
      importer:
        artifactUri:
          constant: s3://bucket/explicit
        typeSchema:
          schemaTitle: system.Dataset
          schemaVersion: 0.0.1
    exec-importer-mixed:
      importer:
        artifactUri:
          runtimeParameter: uri
        typeSchema:
          schemaTitle: system.Dataset
          schemaVersion: 0.0.1
    exec-produce:
      container:
        command:
        - echo
        image: busybox
pipelineInfo:
  name: importer-depends-pipeline
root:
  dag:
    tasks:
      consume:
        componentRef:
          name: comp-consume
        dependentTasks:
        - importer-mixed
        inputs:
          artifacts:
            dataset:
              taskOutputArtifact:
                outputArtifactKey: artifact
                producerTask: importer-mixed
        taskInfo:
          name: consume
      importer-explicit:
        componentRef:
          name: comp-importer-explicit
        dependentTasks:
        - produce-a
        inputs:
          parameters:
            uri:
              runtimeValue:
                constant: s3://bucket/explicit
        taskInfo:
          name: importer-explicit
      importer-mixed:
        componentRef:
          name: comp-importer-mixed
        dependentTasks:
        - importer-explicit
        - produce-b
        inputs:
          parameters:
            uri:
              taskOutputParameter:
                outputParameterKey: Output
                producerTask: produce-a
        taskInfo:
          name: importer-mixed
      produce-a:
        componentRef:
          name: comp-produce-a
        taskInfo:
          name: produce-a
      produce-b:
        componentRef:
          name: comp-produce-b
        taskInfo:
          name: produce-b
schemaVersion: 2.1.0
sdkVersion: kfp-2.17.0
`

const importerInParallelForIR = `
components:
  comp-for-loop-1:
    dag:
      tasks:
        importer:
          componentRef:
            name: comp-importer
          dependentTasks:
          - produce
          inputs:
            parameters:
              uri:
                taskOutputParameter:
                  outputParameterKey: Output
                  producerTask: produce
          taskInfo:
            name: importer
        produce:
          componentRef:
            name: comp-produce
          inputs:
            parameters:
              x:
                componentInputParameter: pipelinechannel--loop-item-param-1
          taskInfo:
            name: produce
    inputDefinitions:
      parameters:
        pipelinechannel--loop-item-param-1:
          parameterType: STRING
  comp-importer:
    executorLabel: exec-importer
    inputDefinitions:
      parameters:
        uri:
          parameterType: STRING
    outputDefinitions:
      artifacts:
        artifact:
          artifactType:
            schemaTitle: system.Dataset
            schemaVersion: 0.0.1
  comp-produce:
    executorLabel: exec-produce
    inputDefinitions:
      parameters:
        x:
          parameterType: STRING
    outputDefinitions:
      parameters:
        Output:
          parameterType: STRING
deploymentSpec:
  executors:
    exec-importer:
      importer:
        artifactUri:
          runtimeParameter: uri
        typeSchema:
          schemaTitle: system.Dataset
          schemaVersion: 0.0.1
    exec-produce:
      container:
        command:
        - echo
        image: busybox
pipelineInfo:
  name: importer-in-parallelfor
root:
  dag:
    tasks:
      for-loop-1:
        componentRef:
          name: comp-for-loop-1
        parameterIterator:
          itemInput: pipelinechannel--loop-item-param-1
          items:
            raw: '["a", "b"]'
        taskInfo:
          name: for-loop-1
schemaVersion: 2.1.0
sdkVersion: kfp-2.17.0
`

const importerAsExitHookIR = `
components:
  comp-cleanup-importer:
    executorLabel: exec-cleanup-importer
    inputDefinitions:
      parameters:
        uri:
          parameterType: STRING
    outputDefinitions:
      artifacts:
        artifact:
          artifactType:
            schemaTitle: system.Dataset
            schemaVersion: 0.0.1
  comp-produce:
    executorLabel: exec-produce
deploymentSpec:
  executors:
    exec-cleanup-importer:
      importer:
        artifactUri:
          constant: s3://bucket/cleanup
        typeSchema:
          schemaTitle: system.Dataset
          schemaVersion: 0.0.1
    exec-produce:
      container:
        command:
        - echo
        image: busybox
pipelineInfo:
  name: importer-exit-hook
root:
  dag:
    tasks:
      cleanup:
        componentRef:
          name: comp-cleanup-importer
        dependentTasks:
        - produce
        inputs:
          parameters:
            uri:
              runtimeValue:
                constant: s3://bucket/cleanup
        taskInfo:
          name: cleanup
        triggerPolicy:
          strategy: ALL_UPSTREAM_TASKS_COMPLETED
      produce:
        componentRef:
          name: comp-produce
        taskInfo:
          name: produce
schemaVersion: 2.1.0
sdkVersion: kfp-2.17.0
`

func compileIRWorkflow(t *testing.T, ir string) (*wfapi.Workflow, error) {
	t.Helper()
	jsonSpec, err := yaml.YAMLToJSON([]byte(ir))
	require.NoError(t, err)
	spec := &pipelinespec.PipelineSpec{}
	require.NoError(t, protojson.Unmarshal(jsonSpec, spec))
	specJSON, err := protojson.Marshal(spec)
	require.NoError(t, err)
	specStruct := &structpb.Struct{}
	require.NoError(t, protojson.Unmarshal(specJSON, specStruct))

	return argocompiler.Compile(
		&pipelinespec.PipelineJob{PipelineSpec: specStruct},
		nil,
		&argocompiler.Options{},
	)
}

func compileAndValidateIR(t *testing.T, ir string) map[string]wfapi.Template {
	t.Helper()
	workflow, err := compileIRWorkflow(t, ir)
	require.NoError(t, err)
	require.NoError(t, util.NewWorkflow(workflow.DeepCopy()).Validate(true, false), "compiled workflow failed Argo validation")
	return templatesByName(workflow)
}

func requireDAGTask(t *testing.T, template wfapi.Template, taskName string) wfapi.DAGTask {
	t.Helper()
	require.NotNil(t, template.DAG, "template %q is not a DAG template", template.Name)
	for _, task := range template.DAG.Tasks {
		if task.Name == taskName {
			return task
		}
	}
	t.Fatalf("task %q not found in template %q", taskName, template.Name)
	return wfapi.DAGTask{}
}

func TestCompileImporterDepends_PropagatesDependentTasks(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	templates := compileAndValidateIR(t, importerDependsExplicitAndImplicitIR)

	root, found := templates["root"]
	require.True(t, found, "root template missing")

	explicitImporter := requireDAGTask(t, root, "importer-explicit")
	assert.Equal(t, "produce-a.Succeeded", explicitImporter.Depends)

	mixedImporter := requireDAGTask(t, root, "importer-mixed")
	assert.Equal(t, "importer-explicit.Succeeded && produce-a.Succeeded && produce-b.Succeeded", mixedImporter.Depends)

	consumerDriver := requireDAGTask(t, root, "consume-driver")
	assert.Equal(t, "importer-mixed.Succeeded", consumerDriver.Depends)
	consumer := requireDAGTask(t, root, "consume")
	assert.Equal(t, "consume-driver.Succeeded", consumer.Depends)
}

func TestCompileImporterDepends_InsideParallelFor(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	templates := compileAndValidateIR(t, importerInParallelForIR)

	loopBody, found := templates["comp-for-loop-1"]
	require.True(t, found, "loop body template missing")

	impTask := requireDAGTask(t, loopBody, "importer")
	assert.Equal(t, "produce.Succeeded", impTask.Depends)

	iterArg := findParameter(impTask.Arguments.Parameters, paramIterationIndexName)
	require.NotNil(t, iterArg, "importer inside loop must receive iteration-index")
	require.NotNil(t, iterArg.Value)
	assert.Equal(t, "{{inputs.parameters.iteration-index}}", iterArg.Value.String())

	assertNoDuplicateParameters(t, templates)
}

func TestCompileImporterDepends_SkipsExitHookDependencies(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	templates := compileAndValidateIR(t, importerAsExitHookIR)

	root, found := templates["root"]
	require.True(t, found, "root template missing")

	hook := exitHookOf(t, root, "produce")
	assert.Equal(t, "exit-hook-root-cleanup", hook.Template)

	hookTemplate, found := templates[hook.Template]
	require.True(t, found, "exit hook template missing")

	cleanupTask := requireDAGTask(t, hookTemplate, "cleanup")
	assert.Empty(t, cleanupTask.Depends, "exit hook importer inside sub-DAG must not depend on parent DAG tasks")
}

func TestCompileImporterDepends_DynamicImporterMetadataFixture(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	pipelineSpec, platformSpec, err := util.LoadPipelineAndPlatformSpec(
		"../../../../../test_data/sdk_compiled_pipelines/valid/pipeline_with_dynamic_importer_metadata.yaml")
	require.NoError(t, err)
	pipelineJSON, err := protojson.Marshal(pipelineSpec)
	require.NoError(t, err)
	pipelineStruct := &structpb.Struct{}
	require.NoError(t, protojson.Unmarshal(pipelineJSON, pipelineStruct))

	workflow, err := argocompiler.Compile(
		&pipelinespec.PipelineJob{PipelineSpec: pipelineStruct},
		platformSpec.GetPlatforms()["kubernetes"],
		&argocompiler.Options{},
	)
	require.NoError(t, err)
	require.NoError(t, util.NewWorkflow(workflow.DeepCopy()).Validate(true, false), "compiled workflow failed Argo validation")

	templates := templatesByName(workflow)
	root, found := templates["root"]
	require.True(t, found, "root template missing")

	firstImporter := requireDAGTask(t, root, "importer")
	assert.Empty(t, firstImporter.Depends)

	dependentImporter := requireDAGTask(t, root, "importer-2")
	assert.Equal(t, "make-name.Succeeded", dependentImporter.Depends)
}

const importerNestedSubDAGIR = `
components:
  comp-importer:
    executorLabel: exec-importer
    inputDefinitions:
      parameters:
        uri:
          parameterType: STRING
    outputDefinitions:
      artifacts:
        artifact:
          artifactType:
            schemaTitle: system.Dataset
            schemaVersion: 0.0.1
  comp-produce:
    executorLabel: exec-produce
  comp-subdag:
    dag:
      tasks:
        inner-importer:
          componentRef:
            name: comp-importer
          dependentTasks:
          - inner-produce
          inputs:
            parameters:
              uri:
                runtimeValue:
                  constant: s3://bucket/inner
          taskInfo:
            name: inner-importer
        inner-produce:
          componentRef:
            name: comp-produce
          taskInfo:
            name: inner-produce
deploymentSpec:
  executors:
    exec-importer:
      importer:
        artifactUri:
          constant: s3://bucket/data
        typeSchema:
          schemaTitle: system.Dataset
          schemaVersion: 0.0.1
    exec-produce:
      container:
        command:
        - echo
        image: busybox
pipelineInfo:
  name: importer-nested-subdag
root:
  dag:
    tasks:
      after-subdag-importer:
        componentRef:
          name: comp-importer
        dependentTasks:
        - subdag
        inputs:
          parameters:
            uri:
              runtimeValue:
                constant: s3://bucket/after
        taskInfo:
          name: after-subdag-importer
      subdag:
        componentRef:
          name: comp-subdag
        taskInfo:
          name: subdag
schemaVersion: 2.1.0
sdkVersion: kfp-2.17.0
`

const importerUnsortedDepsIR = `
components:
  comp-a-produce:
    executorLabel: exec-produce
  comp-importer:
    executorLabel: exec-importer
    inputDefinitions:
      parameters:
        uri:
          parameterType: STRING
    outputDefinitions:
      artifacts:
        artifact:
          artifactType:
            schemaTitle: system.Dataset
            schemaVersion: 0.0.1
  comp-m-produce:
    executorLabel: exec-produce-param
    outputDefinitions:
      parameters:
        Output:
          parameterType: STRING
  comp-z-produce:
    executorLabel: exec-produce
deploymentSpec:
  executors:
    exec-importer:
      importer:
        artifactUri:
          runtimeParameter: uri
        typeSchema:
          schemaTitle: system.Dataset
          schemaVersion: 0.0.1
    exec-produce:
      container:
        command:
        - echo
        image: busybox
    exec-produce-param:
      container:
        command:
        - echo
        image: busybox
pipelineInfo:
  name: importer-sorted-deps
root:
  dag:
    tasks:
      a-produce:
        componentRef:
          name: comp-a-produce
        taskInfo:
          name: a-produce
      importer:
        componentRef:
          name: comp-importer
        dependentTasks:
        - z-produce
        - a-produce
        inputs:
          parameters:
            uri:
              taskOutputParameter:
                outputParameterKey: Output
                producerTask: m-produce
        taskInfo:
          name: importer
      m-produce:
        componentRef:
          name: comp-m-produce
        taskInfo:
          name: m-produce
      z-produce:
        componentRef:
          name: comp-z-produce
        taskInfo:
          name: z-produce
schemaVersion: 2.1.0
sdkVersion: kfp-2.17.0
`

const importerWithConditionAndDepsIR = `
components:
  comp-importer:
    executorLabel: exec-importer
    inputDefinitions:
      parameters:
        uri:
          parameterType: STRING
    outputDefinitions:
      artifacts:
        artifact:
          artifactType:
            schemaTitle: system.Dataset
            schemaVersion: 0.0.1
  comp-produce:
    executorLabel: exec-produce
deploymentSpec:
  executors:
    exec-importer:
      importer:
        artifactUri:
          constant: s3://bucket/cond
        typeSchema:
          schemaTitle: system.Dataset
          schemaVersion: 0.0.1
    exec-produce:
      container:
        command:
        - echo
        image: busybox
pipelineInfo:
  name: importer-condition-error
root:
  dag:
    tasks:
      importer:
        componentRef:
          name: comp-importer
        dependentTasks:
        - produce
        inputs:
          parameters:
            uri:
              runtimeValue:
                constant: s3://bucket/cond
        taskInfo:
          name: importer
        triggerPolicy:
          condition: "inputs.parameter_values['uri'] != ''"
      produce:
        componentRef:
          name: comp-produce
        taskInfo:
          name: produce
schemaVersion: 2.1.0
sdkVersion: kfp-2.17.0
`

func TestCompileImporterDepends_NestedSubDAG(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	templates := compileAndValidateIR(t, importerNestedSubDAGIR)

	subdag, found := templates["comp-subdag"]
	require.True(t, found, "subdag template missing")
	innerImporter := requireDAGTask(t, subdag, "inner-importer")
	assert.Equal(t, "inner-produce.Succeeded", innerImporter.Depends)

	root, found := templates["root"]
	require.True(t, found, "root template missing")
	afterSubdag := requireDAGTask(t, root, "after-subdag-importer")
	assert.Equal(t, "subdag.Succeeded", afterSubdag.Depends)
}

func TestCompileImporterDepends_UnsortedDepsDeterministicOrder(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	templates := compileAndValidateIR(t, importerUnsortedDepsIR)

	root, found := templates["root"]
	require.True(t, found, "root template missing")
	impTask := requireDAGTask(t, root, "importer")
	assert.Equal(t, "a-produce.Succeeded && m-produce.Succeeded && z-produce.Succeeded", impTask.Depends)
}

func TestCompileImporterDepends_RejectsTriggerConditionWithDeps(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	_, err := compileIRWorkflow(t, importerWithConditionAndDepsIR)
	require.ErrorContains(t, err, "triggerPolicy.condition on importer task is not supported")
}
