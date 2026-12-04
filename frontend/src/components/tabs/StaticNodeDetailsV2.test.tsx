/*
 * Copyright 2021 The Kubeflow Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 * https://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

import { render, screen } from '@testing-library/react';
import { testBestPractices } from 'src/TestUtils';
import { CommonTestWrapper } from 'src/TestWrapper';
import { getStaticCollectionBindings, StaticNodeDetailsV2 } from './StaticNodeDetailsV2';
import v2YamlTemplateString from 'src/data/test/lightweight_python_functions_v2_pipeline_rev.yaml?raw';
import v2YamlSubDagTemplateString from 'src/data/test/pipeline_with_loops_and_conditions.yaml?raw';

testBestPractices();

describe('StaticNodeDetailsV2', () => {
  it('Unable to pull node info', async () => {
    render(
      <CommonTestWrapper>
        <StaticNodeDetailsV2
          templateString={''}
          layers={['root']}
          element={{
            data: {
              label: 'train',
            },
            id: 'task.train',
            position: { x: 100, y: 100 },
            type: 'EXECUTION',
          }}
        ></StaticNodeDetailsV2>
      </CommonTestWrapper>,
    );
    screen.getByText('Unable to retrieve node info');
  });
  it('Render Execution node with outputs', async () => {
    render(
      <CommonTestWrapper>
        <StaticNodeDetailsV2
          templateString={v2YamlTemplateString}
          layers={['root']}
          element={{
            data: {
              label: 'preprocess',
            },
            id: 'task.preprocess',
            position: { x: 100, y: 100 },
            type: 'EXECUTION',
          }}
        ></StaticNodeDetailsV2>
      </CommonTestWrapper>,
    );
    screen.getByText('Output Artifacts');
    screen.getByText('output_dataset_one');
    expect(screen.getAllByText('system.Dataset (version: 0.0.1)').length).toEqual(2);

    screen.getByText('Output Parameters');
    screen.getByText('output_bool_parameter_path');
    expect(screen.getAllByText('STRING').length).toEqual(2);

    screen.getByText('Image');
    screen.getByText('python:3.11');

    screen.getByText('Command');
    expect(screen.getAllByText('sh').length).toEqual(2);
    // The yaml file we used in this test has command as follow:
    /*
      sh
      -c

      if ! [ -x "$(command -v pip)" ]; then
          python3 -m ensurepip || python3 -m ensurepip --user || apt-get install python3-pip
      fi

      PIP_DISABLE_PIP_VERSION_CHECK=1 python3 -m pip install --quiet     --no-warn-script-location 'kfp==2.0.0-beta.5' && "$0" "$@"
      sh
      -ec
      program_path=$(mktemp -d)
      ...
    */
    // Thus, we can find 2 'sh'
    screen.getByText('-c');

    screen.getByText('Arguments');
    screen.getByText(/--executor_input/);
  });
  it('Render Execution node with inputs', async () => {
    render(
      <CommonTestWrapper>
        <StaticNodeDetailsV2
          templateString={v2YamlTemplateString}
          layers={['root']}
          element={{
            data: {
              label: 'train',
            },
            id: 'task.train',
            position: { x: 100, y: 100 },
            type: 'EXECUTION',
          }}
        ></StaticNodeDetailsV2>
      </CommonTestWrapper>,
    );
    screen.getByText('Input Artifacts');
    screen.getByText('dataset_two');
    expect(screen.getAllByText('system.Dataset (version: 0.0.1)').length).toEqual(2);

    screen.getByText('Input Parameters');
    screen.getByText('input_bool');
    screen.getByText('input_dict');
    screen.getByText('input_list');
    screen.getByText('message');
    expect(screen.getAllByText('STRING').length).toEqual(1);

    screen.getByText('Image');
    screen.getByText('python:3.11');

    screen.getByText('Command');
    expect(screen.getAllByText('sh').length).toEqual(2);
    // See the details of 'Render Execution node with outputs' test.
    screen.getByText('-c');

    screen.getByText('Arguments');
    screen.getByText(/--executor_input/);
  });
  it('Render Sub DAG node of root layer', async () => {
    render(
      <CommonTestWrapper>
        <StaticNodeDetailsV2
          templateString={v2YamlSubDagTemplateString}
          layers={['root']}
          element={{
            data: {
              label: 'DAG: condition-1',
            },
            id: 'task.condition-1',
            position: { x: 100, y: 100 },
            type: 'SUB_DAG',
          }}
        ></StaticNodeDetailsV2>
      </CommonTestWrapper>,
    );
    expect(screen.queryByRole('button', { name: 'Open Sub-DAG' })).not.toBeInTheDocument();
    screen.getByText('pipelinechannel--flip-coin-op-Output');
    expect(screen.getAllByText('STRING').length).toEqual(2);
  });
  it('Render Sub DAG node of sub layer', async () => {
    render(
      <CommonTestWrapper>
        <StaticNodeDetailsV2
          templateString={v2YamlSubDagTemplateString}
          layers={['root', 'condition-1']}
          element={{
            data: {
              label: 'DAG: for-loop-2',
            },
            id: 'task.for-loop-2',
            position: { x: 100, y: 100 },
            type: 'SUB_DAG',
          }}
        ></StaticNodeDetailsV2>
      </CommonTestWrapper>,
    );
    expect(screen.queryByRole('button', { name: 'Open Sub-DAG' })).not.toBeInTheDocument();
    screen.getByText('pipelinechannel--flip-coin-op-Output');
    expect(screen.getAllByText('STRING').length).toEqual(3);
  });
  it('Render Artifact node', async () => {
    render(
      <CommonTestWrapper>
        <StaticNodeDetailsV2
          templateString={v2YamlTemplateString}
          layers={['root']}
          element={{
            data: {
              label: 'system.Model: model',
            },
            id: 'artifact.train.model',
            position: { x: 100, y: 100 },
            type: 'ARTIFACT',
          }}
        ></StaticNodeDetailsV2>
      </CommonTestWrapper>,
    );
    screen.getByText('Artifact Info');

    screen.getByText('Upstream Task');
    screen.getByText('train');

    screen.getByText('Artifact Name');
    screen.getByText('model');

    screen.getByText('Artifact Type');
    screen.getByText('system.Model (version: 0.0.1)');
  });
  it('Renders a forwarded artifact list member from the pipeline inputs', async () => {
    const templateString = `
pipelineInfo:
  name: forwarded-artifact-list
root:
  inputDefinitions:
    artifacts:
      model:
        artifactType:
          schemaTitle: system.Model
          schemaVersion: 0.0.1
  dag:
    tasks:
      consume:
        taskInfo:
          name: consume
        componentRef:
          name: comp-consume
        inputs:
          artifacts:
            models:
              artifactList:
                items:
                  - componentInputArtifact: model
                  - componentInputArtifact: model
components:
  comp-consume:
    inputDefinitions:
      artifacts:
        models:
          artifactType:
            schemaTitle: system.Model
            schemaVersion: 0.0.1
          isArtifactList: true
deploymentSpec:
  executors: {}
`;
    render(
      <CommonTestWrapper>
        <StaticNodeDetailsV2
          templateString={templateString}
          layers={['root']}
          element={{
            data: { label: 'model' },
            id: 'artifact..model',
            position: { x: 100, y: 100 },
            type: 'ARTIFACT',
          }}
        />
      </CommonTestWrapper>,
    );
    screen.getByText('Artifact Info');
    screen.getByText('Pipeline input');
    screen.getByText('model');
    screen.getByText('system.Model (version: 0.0.1)');
  });
  it('Renders a forwarded artifact list member from a sub-DAG input', async () => {
    const templateString = `
pipelineInfo:
  name: nested-forwarded-artifact-list
root:
  dag:
    tasks:
      inner:
        taskInfo:
          name: inner
        componentRef:
          name: comp-inner
components:
  comp-inner:
    inputDefinitions:
      artifacts:
        model:
          artifactType:
            schemaTitle: system.Dataset
            schemaVersion: 0.0.1
    dag:
      tasks:
        consume:
          taskInfo:
            name: consume
          componentRef:
            name: comp-consume
          inputs:
            artifacts:
              models:
                artifactList:
                  items:
                    - componentInputArtifact: model
  comp-consume:
    inputDefinitions:
      artifacts:
        models:
          artifactType:
            schemaTitle: system.Dataset
            schemaVersion: 0.0.1
          isArtifactList: true
deploymentSpec:
  executors: {}
`;
    render(
      <CommonTestWrapper>
        <StaticNodeDetailsV2
          templateString={templateString}
          layers={['root', 'inner']}
          element={{
            data: { label: 'model' },
            id: 'artifact..model',
            position: { x: 100, y: 100 },
            type: 'ARTIFACT',
          }}
        />
      </CommonTestWrapper>,
    );
    screen.getByText('Artifact Info');
    screen.getByText('DAG input');
    screen.getByText('model');
    screen.getByText('system.Dataset (version: 0.0.1)');
  });
  it('Renders ordered static list bindings with duplicates and selectors', async () => {
    const templateString = `
pipelineInfo:
  name: static-collections
root:
  dag:
    tasks:
      consume:
        taskInfo:
          name: consume
        componentRef:
          name: comp-consume
        inputs:
          artifacts:
            models:
              artifactList:
                items:
                  - taskOutputArtifact:
                      producerTask: trainer-a
                      outputArtifactKey: model
                  - taskOutputArtifact:
                      producerTask: trainer-b
                      outputArtifactKey: model
                  - taskOutputArtifact:
                      producerTask: trainer-a
                      outputArtifactKey: model
          parameters:
            scores:
              parameterList:
                items:
                  - taskOutputParameter:
                      producerTask: evaluate
                      outputParameterKey: metrics
                    parameterExpressionSelector: struct_value.accuracy
components:
  comp-consume:
    inputDefinitions:
      artifacts:
        models:
          artifactType:
            schemaTitle: system.Model
            schemaVersion: 0.0.1
          isArtifactList: true
      parameters:
        scores:
          parameterType: LIST
deploymentSpec:
  executors: {}
`;

    render(
      <CommonTestWrapper>
        <StaticNodeDetailsV2
          templateString={templateString}
          layers={['root']}
          onLayerChange={(layers) => {}}
          element={{
            data: { label: 'consume' },
            id: 'task.consume',
            position: { x: 100, y: 100 },
            type: 'EXECUTION',
          }}
        />
      </CommonTestWrapper>,
    );

    screen.getByText('Static List Bindings');
    expect(screen.getAllByText('models')).toHaveLength(2);
    expect(screen.getAllByText('scores')).toHaveLength(2);

    expect(
      getStaticCollectionBindings({
        inputs: {
          artifacts: {
            models: {
              artifactList: {
                items: [
                  {
                    taskOutputArtifact: {
                      producerTask: 'trainer-a',
                      outputArtifactKey: 'model',
                    },
                  },
                  {
                    taskOutputArtifact: {
                      producerTask: 'trainer-b',
                      outputArtifactKey: 'model',
                    },
                  },
                  {
                    taskOutputArtifact: {
                      producerTask: 'trainer-a',
                      outputArtifactKey: 'model',
                    },
                  },
                ],
              },
            },
          },
          parameters: {
            scores: {
              parameterList: {
                items: [
                  {
                    taskOutputParameter: {
                      producerTask: 'evaluate',
                      outputParameterKey: 'metrics',
                    },
                    parameterExpressionSelector: 'struct_value.accuracy',
                  },
                  { constant: 0.5 },
                  { constant: 'baseline' },
                ],
              },
            },
          },
        },
      }),
    ).toEqual([
      ['models', '["[0] trainer-a.model","[1] trainer-b.model","[2] trainer-a.model"]'],
      [
        'scores',
        '["[0] evaluate.metrics (struct_value.accuracy)","[1] constant 0.5","[2] constant \\"baseline\\""]',
      ],
    ]);
  });
});
