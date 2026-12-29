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

import {
  ComponentSpec,
  ParameterType_ParameterTypeEnum,
  PipelineSpec,
} from 'src/generated/pipeline_spec';
import { KeyValue } from 'src/lib/DetailsTableTypes';
import { getStringEnumKey } from 'src/lib/Utils';
import { getComponentSpec, getLayerComponentSpec, getTaskSpec } from 'src/lib/v2/NodeUtils';
import {
  getKeysFromArtifactNodeKey,
  getTaskKeyFromNodeKey,
  isArtifactNode,
  isTaskNode,
} from 'src/lib/v2/StaticFlow';
import type { PipelineFlowElement } from 'src/lib/v2/FlowTypes';
import * as WorkflowUtils from 'src/lib/v2/WorkflowUtils';
import DetailsTable from '../DetailsTable';

const NODE_INFO_UNKNOWN = (
  <div className='relative flex flex-col h-screen'>
    <div className='absolute top-1/2 left-1/2 transform -translate-x-1/2 -translate-y-1/2'>
      Unable to retrieve node info
    </div>
  </div>
);

interface StaticNodeDetailsV2Props {
  templateString: string;
  layers: string[];
  element: PipelineFlowElement | null;
}

export function StaticNodeDetailsV2({ templateString, layers, element }: StaticNodeDetailsV2Props) {
  if (!element) {
    return NODE_INFO_UNKNOWN;
  }
  if (!templateString.trim()) {
    return NODE_INFO_UNKNOWN;
  }
  try {
    const pipelineSpec = WorkflowUtils.convertYamlToV2PipelineSpec(templateString);
    return (() => {
      if (isTaskNode(element.id)) {
        // Execution and Sub-DAG nodes
        return (
          <TaskNodeDetail
            templateString={templateString}
            pipelineSpec={pipelineSpec}
            element={element}
            layers={layers}
          />
        );
      } else if (isArtifactNode(element.id)) {
        return <ArtifactNodeDetail pipelineSpec={pipelineSpec} element={element} layers={layers} />;
      }
      return NODE_INFO_UNKNOWN;
    })();
  } catch (e) {
    console.error(e);
    return NODE_INFO_UNKNOWN;
  }
}

interface TaskNodeDetailProps {
  templateString: string;
  pipelineSpec: PipelineSpec;
  element: PipelineFlowElement;
  layers: string[];
}

function TaskNodeDetail({ templateString, pipelineSpec, element, layers }: TaskNodeDetailProps) {
  const taskKey = getTaskKeyFromNodeKey(element.id);
  const componentSpec = getComponentSpec(pipelineSpec, layers, taskKey);
  const taskSpec = getTaskSpec(pipelineSpec, layers, taskKey);
  if (!componentSpec || !taskSpec) {
    return NODE_INFO_UNKNOWN;
  }

  const inputArtifacts = getInputArtifacts(componentSpec);
  const inputParameters = getInputParameters(componentSpec);
  const outputArtifacts = getOutputArtifacts(componentSpec);
  const outputParameters = getOutputParameters(componentSpec);
  const staticCollectionBindings = getStaticCollectionBindings(taskSpec);

  const container = WorkflowUtils.getContainer(componentSpec, templateString);
  const args = container?.args;
  const command = container?.command;
  const image = container?.image;

  return (
    <div>
      {inputArtifacts && (
        <div>
          <DetailsTable title='Input Artifacts' fields={inputArtifacts} />
        </div>
      )}
      {inputParameters && (
        <div>
          <DetailsTable title='Input Parameters' fields={inputParameters} />
        </div>
      )}
      {outputArtifacts && (
        <div>
          <DetailsTable title='Output Artifacts' fields={outputArtifacts} />
        </div>
      )}
      {outputParameters && (
        <div>
          <DetailsTable title='Output Parameters' fields={outputParameters} />
        </div>
      )}
      {staticCollectionBindings.length > 0 && (
        <div>
          <DetailsTable title='Static List Bindings' fields={staticCollectionBindings} />
        </div>
      )}
      {image && (
        <div>
          <div className='text-xl font-bold pt-6'>Image</div>
          <div className='font-mono '>{image}</div>
        </div>
      )}
      {command && (
        <div>
          <div className='text-xl font-bold pt-6'>Command</div>
          <div className='font-mono'>
            {command.map((cmd, index) => {
              return (
                <div key={index} style={{ whiteSpace: 'pre-wrap' }}>
                  {cmd}
                </div>
              );
            })}
          </div>
        </div>
      )}
      {args && (
        <div>
          <div className='text-xl font-bold pt-6'>Arguments</div>
          <div className='font-mono'>
            {args.map((arg, index) => {
              return (
                <div key={index} style={{ whiteSpace: 'pre-wrap' }}>
                  {arg}
                </div>
              );
            })}
          </div>
        </div>
      )}
    </div>
  );
}

export function getStaticCollectionBindings(
  taskSpec: NonNullable<ReturnType<typeof getTaskSpec>>,
): Array<KeyValue<string>> {
  const bindings: Array<KeyValue<string>> = [];
  for (const [inputName, inputSpec] of Object.entries(taskSpec.inputs?.artifacts || {})) {
    if (!inputSpec.artifactList) {
      continue;
    }
    bindings.push([
      inputName,
      JSON.stringify(
        inputSpec.artifactList.items.map((item, position) => {
          const source = item.taskOutputArtifact
            ? `${item.taskOutputArtifact.producerTask}.${item.taskOutputArtifact.outputArtifactKey}`
            : `component input ${item.componentInputArtifact}`;
          return `[${position}] ${source}`;
        }),
      ),
    ]);
  }
  for (const [inputName, inputSpec] of Object.entries(taskSpec.inputs?.parameters || {})) {
    if (!inputSpec.parameterList) {
      continue;
    }
    bindings.push([
      inputName,
      JSON.stringify(
        inputSpec.parameterList.items.map((item, position) => {
          if (!item.taskOutputParameter && item.componentInputParameter === undefined) {
            return `[${position}] constant ${JSON.stringify(item.constant ?? null)}`;
          }
          const source = item.taskOutputParameter
            ? `${item.taskOutputParameter.producerTask}.${item.taskOutputParameter.outputParameterKey}`
            : `component input ${item.componentInputParameter}`;
          return item.parameterExpressionSelector
            ? `[${position}] ${source} (${item.parameterExpressionSelector})`
            : `[${position}] ${source}`;
        }),
      ),
    ]);
  }
  return bindings;
}

interface ArtifactNodeDetailProps {
  pipelineSpec: PipelineSpec;
  element: PipelineFlowElement;
  layers: string[];
}

function ArtifactNodeDetail({ pipelineSpec, element, layers }: ArtifactNodeDetailProps) {
  const [taskKey, artifactKey] = getKeysFromArtifactNodeKey(element.id);
  if (!taskKey) {
    return (
      <InputArtifactNodeDetail
        pipelineSpec={pipelineSpec}
        artifactKey={artifactKey}
        layers={layers}
      />
    );
  }
  const componentSpec = getComponentSpec(pipelineSpec, layers, taskKey);

  if (!componentSpec) {
    return NODE_INFO_UNKNOWN;
  }

  const artifactType = getOutputArtifacts(componentSpec).filter((a) => a[0] === artifactKey);
  const artifactInfo = [
    ['Upstream Task', taskKey],
    ['Artifact Name', artifactKey],
    ['Artifact Type', artifactType[0][1]],
  ];
  return (
    <div>
      {artifactInfo && (
        <div>
          <DetailsTable title='Artifact Info' fields={artifactInfo} />
        </div>
      )}
    </div>
  );
}

interface InputArtifactNodeDetailProps {
  pipelineSpec: PipelineSpec;
  artifactKey: string;
  layers: string[];
}

// An artifact node without a producer task is an input of the DAG shown at
// these layers, so its type comes from that DAG's input definitions.
function InputArtifactNodeDetail({
  pipelineSpec,
  artifactKey,
  layers,
}: InputArtifactNodeDetailProps) {
  const componentSpec = getLayerComponentSpec(pipelineSpec, layers);
  const artifactType = componentSpec
    ? getInputArtifacts(componentSpec).find(([key]) => key === artifactKey)
    : undefined;
  if (!componentSpec || !artifactType) {
    return NODE_INFO_UNKNOWN;
  }
  const isPipelineInput = componentSpec === pipelineSpec.root;
  const artifactInfo: Array<KeyValue<string>> = [
    ['Source', isPipelineInput ? 'Pipeline input' : 'DAG input'],
    ['Artifact Name', artifactKey],
    ['Artifact Type', artifactType[1]],
  ];
  return (
    <div>
      <DetailsTable title='Artifact Info' fields={artifactInfo} />
    </div>
  );
}

function getInputArtifacts(componentSpec: ComponentSpec) {
  const inputDefinitions = componentSpec.inputDefinitions;
  const artifacts = inputDefinitions?.artifacts;
  if (!artifacts) {
    return Array<KeyValue<string>>();
  }
  const inputArtifacts: Array<KeyValue<string>> = Object.keys(artifacts).map((key) => {
    const artifactSpec = artifacts[key];
    const type = artifactSpec.artifactType;
    let value = type?.schemaTitle || type?.instanceSchema;
    if (type && type.schemaVersion) {
      value += ' (version: ' + type?.schemaVersion + ')';
    }
    return [key, value];
  });
  return inputArtifacts;
}

function getOutputArtifacts(componentSpec: ComponentSpec) {
  const outputDefinitions = componentSpec.outputDefinitions;
  const artifacts = outputDefinitions?.artifacts;
  if (!artifacts) {
    return Array<KeyValue<string>>();
  }
  const outputArtifacts: Array<KeyValue<string>> = Object.keys(artifacts).map((key) => {
    const artifactSpec = artifacts[key];
    const type = artifactSpec.artifactType;
    let value = type?.schemaTitle || type?.instanceSchema;
    if (type && type.schemaVersion) {
      value += ' (version: ' + type?.schemaVersion + ')';
    }
    return [key, value];
  });
  return outputArtifacts;
}

function getInputParameters(componentSpec: ComponentSpec) {
  const inputDefinitions = componentSpec.inputDefinitions;
  const parameters = inputDefinitions?.parameters;
  if (!parameters) {
    return Array<KeyValue<string>>();
  }
  const inputParameters: Array<KeyValue<string>> = Object.keys(parameters).map((key) => {
    const parameterSpec = parameters[key];
    const type = parameterSpec?.parameterType;
    return [key, getStringEnumKey(ParameterType_ParameterTypeEnum, type)];
  });
  return inputParameters;
}

function getOutputParameters(componentSpec: ComponentSpec) {
  const outputDefinitions = componentSpec.outputDefinitions;
  const parameters = outputDefinitions?.parameters;
  if (!parameters) {
    return Array<KeyValue<string>>();
  }
  const outputParameters: Array<KeyValue<string>> = Object.keys(parameters).map((key) => {
    const parameterSpec = parameters[key];
    const type = parameterSpec?.parameterType;
    return [key, getStringEnumKey(ParameterType_ParameterTypeEnum, type)];
  });
  return outputParameters;
}
