/*
 * Copyright 2018 The Kubeflow Authors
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
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { range } from 'lodash';
import ResourceSelector, { BaseResource, ResourceSelectorProps } from './ResourceSelector';
import TestUtils from '../TestUtils';
import { CommonTestWrapper } from '../TestWrapper';
import { NameWithTooltip } from '../components/CustomTableNameColumn';
import { logger } from '../lib/Utils';
import { vi } from 'vitest';
import { ListRequest } from '../lib/Apis';

class TestResourceSelector extends ResourceSelector {
  public load(request: ListRequest) {
    return this._load(request);
  }
}

describe('ResourceSelector', () => {
  let renderResult: ReturnType<typeof render> | null = null;
  let resourceSelectorRef: React.RefObject<TestResourceSelector> | null = null;

  const updateDialogSpy = vi.fn();
  const selectionChangedCbSpy = vi.fn();
  const listResourceSpy = vi.fn();
  const RESOURCES: BaseResource[] = [
    {
      created_at: new Date(2018, 1, 2, 3, 4, 5),
      description: 'test-1 description',
      id: 'some-id-1',
      name: 'test-1 name',
    },
    {
      created_at: new Date(2018, 10, 9, 8, 7, 6),
      description: 'test-2 description',
      id: 'some-2-id',
      name: 'test-2 name',
    },
  ];

  const selectorColumns = [
    { label: 'Resource name', flex: 1, sortKey: 'name', customRenderer: NameWithTooltip },
    { label: 'Description', flex: 1.5 },
    { label: 'Uploaded on', flex: 1, sortKey: 'created_at' },
  ];

  const testEmptyMessage = 'Test - Sorry, no resources.';
  const testTitle = 'A test selector';

  function generateProps(): ResourceSelectorProps {
    return {
      columns: selectorColumns,
      emptyMessage: testEmptyMessage,
      filterLabel: 'test filter label',
      navigate: vi.fn(),
      initialSortColumn: 'created_at',
      listApi: listResourceSpy as any,
      location: '' as any,
      params: {},
      selectionChanged: selectionChangedCbSpy,
      title: testTitle,
      updateDialog: updateDialogSpy,
    };
  }

  function getResourceSelectorState(): ResourceSelector['state'] | undefined {
    return resourceSelectorRef?.current?.state;
  }

  function getRowById(id: string): HTMLElement {
    const rows = screen.getAllByTestId('table-row');
    const row = rows.find((element) => element.getAttribute('data-row-id') === id);
    if (!row) {
      throw new Error(`Row not found: ${id}`);
    }
    return row;
  }

  async function renderResourceSelector(
    customProps?: Partial<ResourceSelectorProps>,
  ): Promise<void> {
    resourceSelectorRef = React.createRef<TestResourceSelector>();
    const props = { ...generateProps(), ...customProps } as ResourceSelectorProps;
    renderResult = render(
      <CommonTestWrapper>
        <TestResourceSelector ref={resourceSelectorRef} {...props} />
      </CommonTestWrapper>,
    );
    await waitFor(() => {
      expect(listResourceSpy).toHaveBeenCalled();
    });
    await TestUtils.flushPromises();
  }

  beforeEach(() => {
    listResourceSpy.mockReset();
    listResourceSpy.mockImplementation(() => ({
      nextPageToken: 'test-next-page-token',
      resources: RESOURCES,
    }));
    updateDialogSpy.mockReset();
    selectionChangedCbSpy.mockReset();
  });

  afterEach(() => {
    resourceSelectorRef = null;
    vi.restoreAllMocks();
  });

  it('clears the pending selection and replaces resources after a pagination restart', async () => {
    listResourceSpy.mockResolvedValue({ resources: RESOURCES, nextPageToken: 'old-token' });
    const selectionCleared = vi.fn();
    await renderResourceSelector({ selectionCleared });
    fireEvent.click(getRowById('some-id-1'));
    expect(getResourceSelectorState()?.selectedIds).toEqual(['some-id-1']);
    const selectionIsCurrent = selectionChangedCbSpy.mock.calls.at(-1)![1];
    expect(selectionIsCurrent()).toBe(true);
    listResourceSpy.mockClear().mockImplementation(async (token: string) => {
      if (token)
        throw new Response(
          JSON.stringify({
            code: 9,
            details: [
              {
                '@type': 'type.googleapis.com/google.rpc.ErrorInfo',
                domain: 'kubeflow.org',
                reason: 'PAGINATION_RESTART_REQUIRED',
              },
            ],
          }),
          { status: 400 },
        );
      return { resources: [RESOURCES[1]], nextPageToken: '' };
    });
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
    });
    await waitFor(() => expect(selectionCleared).toHaveBeenCalledOnce());
    expect(listResourceSpy).toHaveBeenCalledTimes(2);
    expect(selectionIsCurrent()).toBe(false);
    expect(getResourceSelectorState()?.selectedIds).toEqual([]);
    expect(getResourceSelectorState()?.resources).toEqual([RESOURCES[1]]);
    expect(updateDialogSpy).not.toHaveBeenCalled();
  });

  it('displays resource selector', async () => {
    await renderResourceSelector();
    expect(listResourceSpy).toHaveBeenLastCalledWith('', 20, 'created_at desc', '');
    expect(screen.getByText('test-1 name')).toBeInTheDocument();
    expect(screen.getByText('test-2 name')).toBeInTheDocument();
  });

  it('converts resources into a table rows', async () => {
    const resources: BaseResource[] = [
      {
        created_at: new Date(2018, 1, 2, 3, 4, 5),
        description: 'a description',
        id: 'an-id',
        name: 'a name',
      },
    ];
    listResourceSpy.mockImplementation(() => ({ resources, nextPageToken: '' }));

    await renderResourceSelector();

    expect(getResourceSelectorState()).toHaveProperty('rows', [
      {
        id: 'an-id',
        otherFields: [
          { display_name: undefined, name: 'a name' },
          'a description',
          '2/2/2018, 3:04:05 AM',
        ],
      },
    ]);
  });

  it('retains the selected resource when a list request fails', async () => {
    await renderResourceSelector();
    fireEvent.click(getRowById('some-id-1'));
    listResourceSpy.mockRejectedValueOnce(new Error('unavailable'));
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
    });
    await waitFor(() => expect(updateDialogSpy).toHaveBeenCalled());
    expect(getResourceSelectorState()?.selectedIds).toEqual(['some-id-1']);
    expect(getRowById('some-id-1')).toBeVisible();
  });

  it('shows error dialog if listing fails', async () => {
    TestUtils.makeErrorResponseOnce(listResourceSpy as any, 'woops!');
    TestUtils.makeErrorResponseOnce(listResourceSpy as any, 'woops!');
    vi.spyOn(console, 'error').mockImplementation(() => null);

    await renderResourceSelector();

    expect(updateDialogSpy).toHaveBeenLastCalledWith(
      expect.objectContaining({
        content: 'List request failed with:\nwoops!',
        title: 'Error retrieving resources',
      }),
    );
    expect(getResourceSelectorState()).toHaveProperty('resources', []);
  });

  it('calls selection callback when a resource is selected', async () => {
    await renderResourceSelector();

    expect(getResourceSelectorState()).toHaveProperty('selectedIds', []);

    const row = getRowById(RESOURCES[1].id!);
    act(() => row.click());

    await waitFor(() => {
      expect(selectionChangedCbSpy).toHaveBeenLastCalledWith(
        RESOURCES[1].id!,
        expect.any(Function),
      );
      expect(getResourceSelectorState()).toHaveProperty('selectedIds', [RESOURCES[1].id]);
    });
  });

  it('keeps newer filter results when an older list response finishes later', async () => {
    let finishOld!: (response: { resources: BaseResource[]; nextPageToken: string }) => void;
    listResourceSpy.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          finishOld = resolve;
        }),
    );
    await renderResourceSelector();
    listResourceSpy.mockResolvedValueOnce({ resources: [RESOURCES[1]], nextPageToken: '' });
    await act(async () => {
      await resourceSelectorRef!.current!.load({ filter: 'new-filter' });
      finishOld({ resources: [RESOURCES[0]], nextPageToken: 'old-token' });
    });
    expect(screen.getByText('test-2 name')).toBeInTheDocument();
    expect(screen.queryByText('test-1 name')).not.toBeInTheDocument();
  });

  it.each(['newer request', 'unmount'])('ignores an old list error after %s', async (reason) => {
    let failOld!: (error: Error) => void;
    listResourceSpy.mockImplementationOnce(
      () =>
        new Promise((_, reject) => {
          failOld = reject;
        }),
    );
    await renderResourceSelector();
    if (reason === 'unmount') renderResult!.unmount();
    else {
      await act(async () => {
        await resourceSelectorRef!.current!.load({ filter: 'new-filter' });
      });
    }
    await act(async () => {
      failOld(new Error('Outdated list failure'));
    });
    expect(updateDialogSpy).not.toHaveBeenCalled();
  });

  it('logs error if more than one resource is selected', async () => {
    await renderResourceSelector();
    const loggerSpy = vi.spyOn(logger, 'error').mockImplementation(() => null);

    expect(getResourceSelectorState()).toHaveProperty('selectedIds', []);

    (resourceSelectorRef?.current as any)._selectionChanged([RESOURCES[0].id!, RESOURCES[1].id!]);

    expect(selectionChangedCbSpy).not.toHaveBeenCalled();
    expect(getResourceSelectorState()).toHaveProperty('selectedIds', []);
    expect(loggerSpy).toHaveBeenLastCalledWith('2 resources were selected somehow', [
      RESOURCES[0].id,
      RESOURCES[1].id,
    ]);
  });
});
