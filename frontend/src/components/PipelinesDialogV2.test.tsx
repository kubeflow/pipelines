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

import { render, screen } from '@testing-library/react';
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
    vi.resetAllMocks();
  });

  it('it renders correctly in multi user mode', async () => {
    const tree = render(
      <BuildInfoContext.Provider value={{ apiServerMultiUser: true }}>
        <PipelinesDialogV2 {...generateProps()} />
      </BuildInfoContext.Provider>,
    );
    await flushPromisesInAct();

    expect(listPipelineSpy).toHaveBeenCalledWith('ns', '', 10, 'created_at desc', '', undefined);
    // Verify the display names are shown instead of the names
    screen.getByText('old mock pipeline name');
    screen.getByText('new mock pipeline name');
  });

  it('lists shared-in pipelines with their owner when includeSharedPipelines is set', async () => {
    listPipelineSpy.mockResolvedValue({
      pipelines: [
        { ...oldPipeline, namespace: 'ns' },
        { ...newPipeline, display_name: 'old mock pipeline name', namespace: 'owner-ns' },
      ],
    });
    render(
      <BuildInfoContext.Provider value={{ apiServerMultiUser: true }}>
        <PipelinesDialogV2 {...generateProps()} includeSharedPipelines={true} />
      </BuildInfoContext.Provider>,
    );
    await flushPromisesInAct();

    expect(listPipelineSpy).toHaveBeenCalledWith('ns', '', 10, 'created_at desc', '', true);
    expect(screen.getAllByText('old mock pipeline name')).toHaveLength(2);
    expect(screen.getAllByTestId('shared-from-indicator')).toHaveLength(1);
    screen.getByText('Shared from owner-ns');
  });

  it('does not list shared-in pipelines in the global tab or single user mode', async () => {
    render(
      <BuildInfoContext.Provider value={{ apiServerMultiUser: false }}>
        <PipelinesDialogV2 {...generateProps()} includeSharedPipelines={true} />
      </BuildInfoContext.Provider>,
    );
    await flushPromisesInAct();

    expect(listPipelineSpy).toHaveBeenCalledWith(
      undefined,
      '',
      10,
      'created_at desc',
      '',
      undefined,
    );
    expect(screen.queryByTestId('shared-from-indicator')).toBeNull();
  });

  it('it renders correctly in single user mode', async () => {
    const tree = render(
      <BuildInfoContext.Provider value={{ apiServerMultiUser: false }}>
        <PipelinesDialogV2 {...generateProps()} />
      </BuildInfoContext.Provider>,
    );
    await flushPromisesInAct();

    expect(listPipelineSpy).toHaveBeenCalledWith(
      undefined,
      '',
      10,
      'created_at desc',
      '',
      undefined,
    );
    // Verify the display names are shown instead of the names
    screen.getByText('old mock pipeline name');
    screen.getByText('new mock pipeline name');
  });
});
