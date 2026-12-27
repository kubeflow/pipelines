/*
 * Copyright 2019 The Kubeflow Authors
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

import * as React from 'react';
import { act, render, screen, waitFor } from '@testing-library/react';
import { range } from 'lodash';
import { V2PipelineVersion } from 'src/apisv2/pipeline';
import { Apis, ListRequest } from 'src/lib/Apis';
import TestUtils from 'src/TestUtils';
import { CommonTestWrapper } from 'src/TestWrapper';
import PipelineVersionList, { PipelineVersionListProps } from './PipelineVersionList';
import { vi } from 'vitest';

describe('PipelineVersionList', () => {
  let pipelineVersionListRef: React.RefObject<PipelineVersionList> | null = null;

  let listPipelineVersionsSpy: ReturnType<typeof vi.spyOn>;
  let onErrorSpy: ReturnType<typeof vi.fn>;

  function spyInit() {
    onErrorSpy = vi.fn();
    listPipelineVersionsSpy = vi
      .spyOn(Apis.pipelineServiceApiV2, 'listPipelineVersions')
      .mockResolvedValue({ pipeline_versions: [] });
  }

  function generateProps(): PipelineVersionListProps {
    return {
      navigate: vi.fn(),
      location: { search: '' } as any,
      params: {},
      onError: onErrorSpy,
      pipelineId: 'pipeline',
    };
  }

  async function renderPipelineVersionList(
    customProps?: Partial<PipelineVersionListProps>,
  ): Promise<void> {
    pipelineVersionListRef = React.createRef<PipelineVersionList>();
    const props = { ...generateProps(), ...customProps } as PipelineVersionListProps;
    render(
      <CommonTestWrapper>
        <PipelineVersionList ref={pipelineVersionListRef} {...props} />
      </CommonTestWrapper>,
    );
    await waitFor(() => {
      expect(listPipelineVersionsSpy).toHaveBeenCalled();
    });
    await TestUtils.flushPromises();
  }

  async function mountWithNPipelineVersions(n: number): Promise<void> {
    listPipelineVersionsSpy.mockResolvedValue({
      pipeline_versions: range(n).map((i) => ({
        pipeline_version_id: 'test-pipeline-version-id' + i,
        display_name: 'test pipeline version name' + i,
      })),
    });
    await renderPipelineVersionList();
  }

  beforeEach(() => {
    spyInit();
  });

  afterEach(() => {
    pipelineVersionListRef = null;
    vi.resetAllMocks();
  });

  it('renders an empty list with empty state message', async () => {
    await renderPipelineVersionList();
    expect(screen.getByText('No pipeline versions found.')).toBeInTheDocument();
  });

  it('renders a list of one pipeline version', async () => {
    listPipelineVersionsSpy.mockResolvedValue({
      pipeline_versions: [
        {
          created_at: new Date(2018, 8, 22, 11, 5, 48),
          display_name: 'pipelineversion1',
          name: 'pipelineversion1',
        } as V2PipelineVersion,
      ],
    });
    await renderPipelineVersionList();
    expect(screen.getByText('pipelineversion1')).toBeInTheDocument();
  });

  it('renders a list of one pipeline version with description', async () => {
    listPipelineVersionsSpy.mockResolvedValue({
      pipeline_versions: [
        {
          created_at: new Date(2018, 8, 22, 11, 5, 48),
          display_name: 'pipelineversion1',
          name: 'pipelineversion1',
          description: 'pipelineversion1 description',
        } as V2PipelineVersion,
      ],
    });
    await renderPipelineVersionList();
    expect(screen.getByText('pipelineversion1')).toBeInTheDocument();
    expect(screen.getByText('pipelineversion1 description')).toBeInTheDocument();
  });

  it('renders a list of one pipeline version without created date', async () => {
    listPipelineVersionsSpy.mockResolvedValue({
      pipeline_versions: [
        {
          display_name: 'pipelineversion1',
          name: 'pipelineversion1',
        } as V2PipelineVersion,
      ],
    });
    await renderPipelineVersionList();
    expect(screen.getByText('pipelineversion1')).toBeInTheDocument();
  });

  it('renders a list of one pipeline version with error', async () => {
    listPipelineVersionsSpy.mockResolvedValue({
      pipeline_versions: [
        {
          created_at: new Date(2018, 8, 22, 11, 5, 48),
          error: 'oops! could not load pipeline',
          display_name: 'pipeline1',
          name: 'pipeline1',
        } as V2PipelineVersion,
      ],
    });
    await renderPipelineVersionList();
    expect(screen.getByText('pipeline1')).toBeInTheDocument();
  });

  it('retains the displayed pipeline version when reloading fails', async () => {
    await mountWithNPipelineVersions(1);
    listPipelineVersionsSpy.mockRejectedValueOnce(new Error('unavailable'));
    await act(async () => {
      await (pipelineVersionListRef!.current as any)._loadPipelineVersions({});
    });
    expect(onErrorSpy).toHaveBeenCalled();
    expect(screen.getByText('test pipeline version name0')).toBeVisible();
  });

  it('calls Apis to list pipeline versions, sorted by creation time in descending order', async () => {
    await mountWithNPipelineVersions(2);
    // We call the internal load method directly via ref. This is how
    // CustomTable triggers data loading, so it's an accepted pattern
    // across all table-based test files.
    await act(async () => {
      await (pipelineVersionListRef?.current as any)._loadPipelineVersions({
        pageSize: 10,
        pageToken: '',
        sortBy: 'created_at',
      } as ListRequest);
    });
    expect(listPipelineVersionsSpy).toHaveBeenLastCalledWith(
      'pipeline',
      '',
      10,
      'created_at',
      undefined,
    );
  });

  it('calls Apis to list pipeline versions, sorted by pipeline version name in descending order', async () => {
    await mountWithNPipelineVersions(3);
    await act(async () => {
      await (pipelineVersionListRef?.current as any)._loadPipelineVersions({
        pageSize: 10,
        pageToken: '',
        sortBy: 'name',
      } as ListRequest);
    });
    expect(listPipelineVersionsSpy).toHaveBeenLastCalledWith('pipeline', '', 10, 'name', undefined);
  });
});
