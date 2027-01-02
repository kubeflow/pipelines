/*
 * Copyright 2023 The Kubeflow Authors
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

import userEvent from '@testing-library/user-event';
import { render, screen, act } from '@testing-library/react';
import { SpyInstance } from 'vitest';
import PipelinesDialogV2, { PipelinesDialogV2Props } from './PipelinesDialogV2';
import { PageProps } from 'src/pages/Page';
import { Apis, PipelineSortKeys } from 'src/lib/Apis';
import { V2Pipeline, V2ListPipelinesResponse } from 'src/apisv2/pipeline';
import { flushPromisesInAct } from 'src/TestUtils';
import { BuildInfoContext } from 'src/lib/BuildInfo';
import { NameWithTooltip } from 'src/components/CustomTableNameColumn';

function generateProps(): PipelinesDialogV2Props {
  return {
    ...generatePageProps(),
    open: true,
    selectorDialog: '',
    onClose: vi.fn(),
    namespace: 'ns',
    pipelineSelectorColumns: [
      {
        customRenderer: NameWithTooltip,
        flex: 1,
        label: 'Pipeline name',
        sortKey: PipelineSortKeys.DISPLAY_NAME,
      },
      { label: 'Description', flex: 2 },
      { label: 'Uploaded on', flex: 1, sortKey: PipelineSortKeys.CREATED_AT },
    ],
  };
}

function generatePageProps(): PageProps {
  return {
    navigate: vi.fn(),
    location: '' as any,
    params: {},
    toolbarProps: {} as any,
    updateBanner: vi.fn(),
    updateDialog: vi.fn(),
    updateSnackbar: vi.fn(),
    updateToolbar: vi.fn(),
  };
}

const oldPipeline: V2Pipeline = {
  pipeline_id: 'old-run-pipeline-id',
  name: 'old-mock-pipeline-name',
  display_name: 'old mock pipeline name',
};

const newPipeline: V2Pipeline = {
  pipeline_id: 'new-run-pipeline-id',
  name: 'new-mock-pipeline-name',
  display_name: 'new mock pipeline name',
};

describe('PipelinesDialog', () => {
  let listPipelineSpy: SpyInstance;

  beforeEach(() => {
    vi.clearAllMocks();
    listPipelineSpy = vi
      .spyOn(Apis.pipelineServiceApiV2, 'listPipelines')
      .mockImplementation((...args) => {
        const response: V2ListPipelinesResponse = {
          pipelines: [oldPipeline, newPipeline],
          total_size: 2,
        };
        return Promise.resolve(response);
      });
  });

  afterEach(async () => {
    vi.restoreAllMocks();
  });

  it('it renders correctly in multi user mode', async () => {
    const tree = render(
      <BuildInfoContext.Provider value={{ apiServerMultiUser: true }}>
        <PipelinesDialogV2 {...generateProps()} />
      </BuildInfoContext.Provider>,
    );
    await flushPromisesInAct();

    expect(listPipelineSpy.mock.calls.at(-1)?.slice(0, 5)).toEqual([
      'ns',
      '',
      10,
      'created_at desc',
      '',
    ]);
    expect(listPipelineSpy.mock.calls.at(-1)?.[5]).toBeUndefined();
    // Verify the display names are shown instead of the names
    screen.getByText('old mock pipeline name');
    screen.getByText('new mock pipeline name');
  });

  function picker(props: PipelinesDialogV2Props) {
    return (
      <BuildInfoContext.Provider value={{ apiServerMultiUser: true }}>
        <PipelinesDialogV2 {...props} includeSharedPipelines />
      </BuildInfoContext.Provider>
    );
  }

  it('confirms the foreign duplicate by ID and drops sharing on the global tab', async () => {
    const props = generateProps();
    const owner = 'a'.repeat(63);
    const foreign = { ...newPipeline, display_name: oldPipeline.display_name, namespace: owner };
    listPipelineSpy.mockResolvedValue({
      pipelines: [{ ...oldPipeline, namespace: 'ns' }, foreign],
    });
    const get = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipeline').mockResolvedValue(foreign);
    render(picker(props));
    const chip = await screen.findByTestId('shared-from-indicator');
    expect(chip).toHaveAccessibleName('Shared from ' + owner);
    expect(listPipelineSpy.mock.calls.at(-1)?.[0]).toBe('ns');
    expect(listPipelineSpy.mock.calls.at(-1)?.[5]).toBe(true);
    expect(screen.getAllByText(oldPipeline.display_name!)).toHaveLength(2);
    await userEvent.click(chip);
    expect(get).toHaveBeenCalledWith(foreign.pipeline_id);
    await userEvent.click(screen.getByRole('button', { name: 'Use this pipeline' }));
    expect(props.onClose).toHaveBeenCalledWith(true, foreign);
    await userEvent.click(screen.getByText('Shared'));
    await flushPromisesInAct();
    expect(listPipelineSpy.mock.calls.at(-1)?.[0]).toBeUndefined();
    expect(listPipelineSpy.mock.calls.at(-1)?.[5]).toBeUndefined();
    expect(screen.queryByTestId('shared-from-indicator')).toBeNull();
  });

  it('clears selections on namespace changes and ignores late responses', async () => {
    const props = generateProps();
    const pending = Promise.withResolvers<V2Pipeline>();
    const get = vi
      .spyOn(Apis.pipelineServiceApiV2, 'getPipeline')
      .mockResolvedValueOnce(oldPipeline)
      .mockReturnValueOnce(pending.promise);
    const { rerender } = render(picker(props));
    const confirm = screen.getByRole('button', { name: 'Use this pipeline' });
    await userEvent.click(await screen.findByText(oldPipeline.display_name!));
    expect(confirm).toBeEnabled();
    rerender(picker({ ...props, namespace: 'other' }));
    expect(confirm).toBeDisabled();
    await userEvent.click(await screen.findByText(newPipeline.display_name!));
    expect(listPipelineSpy.mock.calls.at(-1)?.[0]).toBe('other');
    expect(get).toHaveBeenCalledTimes(2);
    rerender(picker(props));
    await act(async () => pending.resolve(newPipeline));
    expect(confirm).toBeDisabled();
    expect(listPipelineSpy.mock.calls.at(-1)?.[0]).toBe('ns');
  });

  it('it renders correctly in single user mode', async () => {
    const tree = render(
      <BuildInfoContext.Provider value={{ apiServerMultiUser: false }}>
        <PipelinesDialogV2 {...generateProps()} includeSharedPipelines />
      </BuildInfoContext.Provider>,
    );
    await flushPromisesInAct();

    expect(listPipelineSpy.mock.calls.at(-1)?.slice(0, 5)).toEqual([
      undefined,
      '',
      10,
      'created_at desc',
      '',
    ]);
    expect(listPipelineSpy.mock.calls.at(-1)?.[5]).toBeUndefined();
    // Verify the display names are shown instead of the names
    screen.getByText('old mock pipeline name');
    screen.getByText('new mock pipeline name');
  });
});
