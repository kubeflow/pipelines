/*
 * Copyright 2026 The Kubeflow Authors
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

import { ParameterType_ParameterTypeEnum } from 'src/generated/pipeline_spec/pipeline_spec';
import { getParameterStateForTemplate, type SpecParameters } from './NewRunParametersUtils';

const parameter = (parameterType: ParameterType_ParameterTypeEnum, defaultValue: any) =>
  ({ parameterType, defaultValue, isOptional: false }) as any;

describe('getParameterStateForTemplate', () => {
  it('preserves only edited values with matching names and declared types', () => {
    const previousSpecParameters: SpecParameters = {
      edited: parameter(ParameterType_ParameterTypeEnum.STRING, 'old default'),
      untouched: parameter(ParameterType_ParameterTypeEnum.STRING, 'old untouched'),
      changedType: parameter(ParameterType_ParameterTypeEnum.STRING, 'old type'),
      removed: parameter(ParameterType_ParameterTypeEnum.STRING, 'remove me'),
    };
    const nextSpecParameters: SpecParameters = {
      edited: parameter(ParameterType_ParameterTypeEnum.STRING, 'new default'),
      untouched: parameter(ParameterType_ParameterTypeEnum.STRING, 'new untouched'),
      changedType: parameter(ParameterType_ParameterTypeEnum.NUMBER_INTEGER, 42),
      added: parameter(ParameterType_ParameterTypeEnum.STRING, 'new parameter'),
    };

    const state = getParameterStateForTemplate(
      nextSpecParameters,
      previousSpecParameters,
      {
        edited: 'user value',
        untouched: 'old untouched',
        changedType: 'not a number',
        removed: 'stale value',
      },
      ['edited', 'changedType', 'removed'],
    );

    expect(state.updatedParameters).toEqual({
      edited: 'user value',
      untouched: 'new untouched',
      changedType: '42',
      added: 'new parameter',
    });
    expect(state.runtimeParameters).toEqual({
      edited: 'user value',
      untouched: 'new untouched',
      changedType: 42,
      added: 'new parameter',
    });
    expect(state.runtimeParameters).not.toHaveProperty('removed');
  });
});
