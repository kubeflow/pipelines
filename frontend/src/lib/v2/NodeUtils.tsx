// Copyright 2023 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import { ComponentSpec, PipelineSpec } from 'src/generated/pipeline_spec';
import { isRuntimeIterationLayer } from './RuntimeLayerUtils';

// Returns the DAG task names below root, skipping runtime iteration layers.
function getSpecLayers(layers: string[]) {
  return layers
    .filter((layer, index) => !isRuntimeIterationLayer(layer, layers[index - 1]))
    .slice(1);
}

function getTaskLayers(layers: string[], taskKey: string) {
  return [...getSpecLayers(layers), taskKey];
}

/** Returns the component spec of the DAG shown at the given layers. */
export function getLayerComponentSpec(
  pipelineSpec: PipelineSpec,
  layers: string[],
): ComponentSpec | null {
  let componentSpec = pipelineSpec.root;
  for (const layer of getSpecLayers(layers)) {
    const componentName = componentSpec?.dag?.tasks[layer]?.componentRef?.name;
    componentSpec = componentName ? pipelineSpec.components[componentName] : undefined;
    if (!componentSpec) {
      return null;
    }
  }
  return componentSpec ?? null;
}

export function getComponentSpec(pipelineSpec: PipelineSpec, layers: string[], taskKey: string) {
  let currentDag = pipelineSpec.root?.dag;
  const taskLayers = getTaskLayers(layers, taskKey);
  let componentSpec;
  for (let i = 0; i < taskLayers.length; i++) {
    const pipelineTaskSpec = currentDag?.tasks[taskLayers[i]];
    const componentName = pipelineTaskSpec?.componentRef?.name;
    if (!componentName) {
      return null;
    }
    componentSpec = pipelineSpec.components[componentName];
    if (!componentSpec) {
      return null;
    }
    currentDag = componentSpec.dag;
  }
  return componentSpec;
}

export function getTaskSpec(pipelineSpec: PipelineSpec, layers: string[], taskKey: string) {
  let currentDag = pipelineSpec.root?.dag;
  const taskLayers = getTaskLayers(layers, taskKey);
  for (let index = 0; index < taskLayers.length; index++) {
    const taskSpec = currentDag?.tasks[taskLayers[index]];
    if (!taskSpec || index === taskLayers.length - 1) {
      return taskSpec || null;
    }
    const componentName = taskSpec.componentRef?.name;
    if (!componentName) {
      return null;
    }
    currentDag = pipelineSpec.components[componentName]?.dag;
  }
  return null;
}
