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

import { ResponseError } from 'src/generated/openapi/runtime';
import userEvent from '@testing-library/user-event';
import * as React from 'react';
vi.mock('src/components/shell/ThemeProvider', () => ({
  useTheme: () => ({ themeClassName: 'kfp-theme' }),
}));

import * as Utils from 'src/lib/Utils';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import RunList, { RunListProps } from './RunList';
import TestUtils, { flushPromisesInAct } from 'src/TestUtils';
import { produce } from 'immer';
import { V2Filter, V2PredicateOperation } from 'src/apisv2/filter';
import { V2Run, V2RunStorageState, V2RuntimeState } from 'src/apisv2/run';
import { Apis, RunSortKeys, ListRequest } from 'src/lib/Apis';
import { range } from 'lodash';
import { CommonTestWrapper } from 'src/TestWrapper';
import { vi } from 'vitest';

class RunListTest extends RunList {
  public _loadRuns(request: ListRequest): Promise<string> {
    return super._loadRuns(request);
  }
}

describe('RunList', () => {
  let renderResult: ReturnType<typeof render> | null = null;
  let runListRef: React.RefObject<RunListTest> | null = null;

  let onErrorSpy: ReturnType<typeof vi.fn>;
  let listRunsSpy: ReturnType<typeof vi.spyOn>;
  let getRunSpy: ReturnType<typeof vi.spyOn>;
  let getPipelineVersionSpy: ReturnType<typeof vi.spyOn>;
  let listPipelineVersionsSpy: ReturnType<typeof vi.spyOn>;
  let listExperimentsSpy: ReturnType<typeof vi.spyOn>;
  let formatDateStringSpy: ReturnType<typeof vi.spyOn>;

  function generateProps(): RunListProps {
    return {
      navigate: vi.fn(),
      location: { search: '' } as any,
      params: {},
      onError: onErrorSpy,
    };
  }

  function createRunListInstance(props?: RunListProps): RunListTest {
    return new RunListTest(props || generateProps());
  }

  function getRunListInstance(): RunListTest {
    if (!runListRef?.current) {
      throw new Error('RunList instance is not available');
    }
    return runListRef.current;
  }

  function getRunListState(): RunList['state'] | undefined {
    return runListRef?.current?.state;
  }

  async function renderRunList(props?: RunListProps): Promise<void> {
    runListRef = React.createRef<RunListTest>();
    renderResult = render(
      <CommonTestWrapper>
        <RunListTest ref={runListRef} {...(props || generateProps())} />
      </CommonTestWrapper>,
    );
    await flushPromisesInAct();
  }

  async function waitForRunListLoad(): Promise<void> {
    await waitFor(() => {
      expect(listRunsSpy).toHaveBeenCalled();
    });
    await flushPromisesInAct();
  }

  async function waitForRunMaskLoadForIds(runIds: string[]): Promise<void> {
    await waitFor(() => {
      runIds.forEach((id) => expect(getRunSpy).toHaveBeenCalledWith(id));
    });
    await flushPromisesInAct();
  }

  async function callLoadRuns(request: ListRequest): Promise<void> {
    await act(async () => {
      await getRunListInstance()._loadRuns(request);
    });
    await flushPromisesInAct();
  }

  function mockNRuns(n: number, runTemplate: Partial<V2Run>): void {
    getRunSpy.mockImplementation((id) => {
      const pipelineVersionRef = {
        pipeline_id: 'testpipeline' + id,
        pipeline_version_id: 'testversion' + id,
      };
      return Promise.resolve(
        produce(runTemplate, (draft) => {
          draft = draft || {};
          draft.run_id = id;
          draft.display_name = 'run with id: ' + id;
          draft.pipeline_version_reference = pipelineVersionRef;
          draft.state = draft.state || V2RuntimeState.SUCCEEDED;
        }),
      );
    });

    listRunsSpy.mockImplementation(() =>
      Promise.resolve({
        runs: range(1, n + 1).map((i) => {
          if (runTemplate) {
            const pipelineVersionRef = {
              pipeline_id: 'testpipeline' + i,
              pipeline_version_id: 'testversion' + i,
            };
            return produce(runTemplate as Partial<V2Run>, (draft) => {
              draft.run_id = 'testrun' + i;
              draft.display_name = 'run with id: testrun' + i;
              draft.pipeline_version_reference = pipelineVersionRef;
              draft.state = draft.state || V2RuntimeState.SUCCEEDED;
            });
          }
          return {
            run_id: 'testrun' + i,
            display_name: 'run with id: testrun' + i,
            pipeline_version_reference: {
              pipeline_id: 'testpipeline' + i,
              pipeline_version_id: 'testversion' + i,
            },
            state: V2RuntimeState.SUCCEEDED,
          } as V2Run;
        }),
      }),
    );

    getPipelineVersionSpy.mockImplementation(() => ({
      display_name: 'some pipeline version',
      pipeline_id: 'pipeline-id',
      pipeline_version_id: 'pipeline-version-id',
    }));
    listExperimentsSpy.mockImplementation(() => ({ experiments: [] }));
  }

  function renderRenderer(element: React.ReactElement) {
    render(<CommonTestWrapper>{element}</CommonTestWrapper>);
  }

  beforeEach(() => {
    onErrorSpy = vi.fn();
    listRunsSpy = vi.spyOn(Apis.runServiceApiV2, 'listRuns').mockResolvedValue({ runs: [] });
    getRunSpy = vi.spyOn(Apis.runServiceApiV2, 'getRun').mockResolvedValue({} as V2Run);
    getPipelineVersionSpy = vi
      .spyOn(Apis.pipelineServiceApiV2, 'getPipelineVersion')
      .mockResolvedValue({
        display_name: 'some pipeline version',
        pipeline_id: 'pipeline-id',
        pipeline_version_id: 'pipeline-version-id',
      } as any);
    listPipelineVersionsSpy = vi
      .spyOn(Apis.pipelineServiceApiV2, 'listPipelineVersions')
      .mockRejectedValue(new Error('not mocked for this test'));
    listExperimentsSpy = vi
      .spyOn(Apis.experimentServiceApiV2, 'listExperiments')
      .mockResolvedValue({ experiments: [] } as any);
    formatDateStringSpy = vi.spyOn(Utils, 'formatDateString').mockImplementation((date) => {
      return date ? '1/2/2019, 12:34:56 PM' : '-';
    });
  });

  afterEach(() => {
    runListRef = null;
    vi.resetAllMocks();
  });

  it('combines status and date predicates and clears them independently', async () => {
    await renderRunList();
    await userEvent.click(screen.getByRole('button', { name: 'Filter status' }));
    await userEvent.click(
      await screen.findByRole('menuitemradio', { name: 'Failed', exact: true }),
    );
    await userEvent.click(screen.getByRole('button', { name: 'Filter started' }));
    await userEvent.click(await screen.findByRole('menuitemradio', { name: 'Last 7 days' }));
    await waitFor(() => {
      const filter = JSON.parse(decodeURIComponent(listRunsSpy.mock.calls.at(-1)![5] as string));
      expect(filter.predicates).toEqual(
        expect.arrayContaining([
          { key: 'state', operation: 'EQUALS', string_value: 'FAILED' },
          {
            key: 'created_at',
            operation: 'GREATER_THAN_EQUALS',
            timestamp_value: expect.any(String),
          },
        ]),
      );
    });
    await userEvent.click(screen.getByRole('button', { name: 'Clear Status: failed filter' }));
    await waitFor(() => {
      const filter = JSON.parse(decodeURIComponent(listRunsSpy.mock.calls.at(-1)![5] as string));
      expect(filter.predicates.some((p: { key: string }) => p.key === 'state')).toBe(false);
      expect(filter.predicates.some((p: { key: string }) => p.key === 'created_at')).toBe(true);
    });
  });

  it('loads experiment metadata while the run response is pending', async () => {
    await renderRunList();
    listExperimentsSpy.mockClear();
    let finishRuns!: (value: { runs: V2Run[] }) => void;
    listRunsSpy.mockImplementationOnce(() => new Promise((resolve) => (finishRuns = resolve)));
    let pending!: Promise<string>;
    act(() => {
      pending = getRunListInstance()._loadRuns({});
    });
    expect(listExperimentsSpy).toHaveBeenCalledTimes(1);
    expect(screen.queryByRole('link', { name: 'Concurrent run' })).not.toBeInTheDocument();
    await act(async () => {
      finishRuns({ runs: [{ run_id: 'concurrent', display_name: 'Concurrent run' }] });
      await pending;
    });
    expect(await screen.findByRole('link', { name: 'Concurrent run' })).toBeInTheDocument();
  });

  it('ignores stale metadata when a newer run load completes first', async () => {
    await renderRunList();
    let finishExperiments!: (value: { experiments: [] }) => void;
    listExperimentsSpy.mockImplementationOnce(
      () => new Promise((resolve) => (finishExperiments = resolve)),
    );
    listRunsSpy.mockResolvedValueOnce({
      runs: [{ run_id: 'old', display_name: 'Old response' }],
    });
    let pending!: Promise<string>;
    act(() => {
      pending = getRunListInstance()._loadRuns({});
    });
    listRunsSpy.mockResolvedValueOnce({
      runs: [{ run_id: 'new', display_name: 'New response' }],
    });
    await callLoadRuns({});
    await act(async () => {
      finishExperiments({ experiments: [] });
      await pending;
    });
    expect(screen.getByRole('link', { name: 'New response' })).toBeInTheDocument();
    expect(screen.queryByRole('link', { name: 'Old response' })).not.toBeInTheDocument();
  });

  it('renders the empty experience', async () => {
    await renderRunList();
    await waitForRunListLoad();
    expect(screen.getByText('No available runs found.')).toBeInTheDocument();
  });

  describe('in archived state', () => {
    it('renders the empty experience', async () => {
      const props = generateProps();
      props.storageState = V2RunStorageState.ARCHIVED;
      await renderRunList(props);
      await waitForRunListLoad();
      expect(screen.getByText('No archived runs found.')).toBeInTheDocument();
    });

    it('loads runs whose storage state is not ARCHIVED when storage state equals AVAILABLE', async () => {
      mockNRuns(1, {});
      const props = generateProps();
      props.storageState = V2RunStorageState.AVAILABLE;
      await renderRunList(props);
      await waitForRunListLoad();
      listRunsSpy.mockClear();

      await callLoadRuns({});

      expect(Apis.runServiceApiV2.listRuns).toHaveBeenLastCalledWith(
        undefined,
        undefined,
        undefined,
        undefined,
        undefined,
        encodeURIComponent(
          JSON.stringify({
            predicates: [
              {
                key: 'storage_state',
                operation: V2PredicateOperation.NOT_EQUALS,
                string_value: V2RunStorageState.ARCHIVED.toString(),
              },
            ],
          } as V2Filter),
        ),
        true,
      );
    });

    it('loads runs whose storage state is ARCHIVED when storage state equals ARCHIVED', async () => {
      mockNRuns(1, {});
      const props = generateProps();
      props.storageState = V2RunStorageState.ARCHIVED;
      await renderRunList(props);
      await waitForRunListLoad();
      listRunsSpy.mockClear();

      await callLoadRuns({});

      expect(Apis.runServiceApiV2.listRuns).toHaveBeenLastCalledWith(
        undefined,
        undefined,
        undefined,
        undefined,
        undefined,
        encodeURIComponent(
          JSON.stringify({
            predicates: [
              {
                key: 'storage_state',
                operation: V2PredicateOperation.EQUALS,
                string_value: V2RunStorageState.ARCHIVED.toString(),
              },
            ],
          } as V2Filter),
        ),
        true,
      );
    });

    it('augments request filter with storage state predicates', async () => {
      mockNRuns(1, {});
      const props = generateProps();
      props.storageState = V2RunStorageState.ARCHIVED;
      await renderRunList(props);
      await waitForRunListLoad();
      listRunsSpy.mockClear();

      await callLoadRuns({
        filter: encodeURIComponent(
          JSON.stringify({
            predicates: [{ key: 'k', op: 'op', string_value: 'val' }],
          }),
        ),
      });
      expect(Apis.runServiceApiV2.listRuns).toHaveBeenLastCalledWith(
        undefined,
        undefined,
        undefined,
        undefined,
        undefined,
        encodeURIComponent(
          JSON.stringify({
            predicates: [
              {
                key: 'k',
                op: 'op',
                string_value: 'val',
              },
              {
                key: 'storage_state',
                operation: V2PredicateOperation.EQUALS,
                string_value: V2RunStorageState.ARCHIVED.toString(),
              },
            ],
          } as V2Filter),
        ),
        true,
      );
    });
  });

  it('loads one run', async () => {
    mockNRuns(1, {});
    const props = generateProps();
    await renderRunList(props);
    await waitForRunListLoad();

    expect(screen.getByText('run with id: testrun1')).toBeInTheDocument();
    expect(screen.queryByText('run with id: testrun2')).toBeNull();
  });

  it('reloads the run when refresh is called', async () => {
    mockNRuns(0, {});
    const props = generateProps();
    await renderRunList(props);
    await waitForRunListLoad();
    listRunsSpy.mockClear();

    await act(async () => {
      await getRunListInstance().refresh();
    });
    await waitFor(() => {
      expect(Apis.runServiceApiV2.listRuns).toHaveBeenCalledTimes(1);
    });

    expect(Apis.runServiceApiV2.listRuns).toHaveBeenLastCalledWith(
      undefined,
      undefined,
      '',
      20,
      RunSortKeys.CREATED_AT + ' desc',
      '',
      true,
    );
    expect(props.onError).not.toHaveBeenCalled();
  });

  it('recovers a structured cursor rejection through the real list loader without changing its filter', async () => {
    listRunsSpy.mockResolvedValue({
      runs: [{ run_id: 'old', display_name: 'old page' }],
      next_page_token: 'old-token',
    });
    const props = generateProps();
    props.storageState = V2RunStorageState.ARCHIVED;
    await renderRunList(props);
    await waitForRunListLoad();
    const initialQuery = listRunsSpy.mock.calls.at(-1)!;
    listRunsSpy.mockClear().mockImplementation(async (_namespace, _experiment, token) => {
      if (token)
        throw new ResponseError(
          new Response(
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
          ),
        );
      return {
        runs: [{ run_id: 'fresh', display_name: 'fresh page' }],
        next_page_token: 'fresh-token',
      };
    });
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
    });
    await waitFor(() => expect(screen.getByText('fresh page')).toBeInTheDocument());
    expect(listRunsSpy).toHaveBeenCalledTimes(2);
    expect(listRunsSpy.mock.calls[1]).toEqual(initialQuery);
    expect(screen.queryByText('old page')).not.toBeInTheDocument();
    expect(props.onError).not.toHaveBeenCalled();
    expect(screen.getByRole('button', { name: 'Previous page' })).toBeDisabled();
  });

  it('loads multiple runs', async () => {
    mockNRuns(5, {});
    const props = generateProps();
    await renderRunList(props);
    await waitForRunListLoad();

    expect(screen.getByText('run with id: testrun1')).toBeInTheDocument();
    expect(screen.getByText('run with id: testrun2')).toBeInTheDocument();
    expect(screen.getByText('run with id: testrun3')).toBeInTheDocument();
    expect(screen.getByText('run with id: testrun4')).toBeInTheDocument();
    expect(screen.getByText('run with id: testrun5')).toBeInTheDocument();
  });

  it('calls error callback when loading runs fails', async () => {
    listRunsSpy.mockRejectedValue(new Error('bad stuff happened'));
    const props = generateProps();
    await renderRunList(props);
    await waitFor(() => {
      expect(props.onError).toHaveBeenLastCalledWith(
        'Error: failed to fetch runs.',
        new Error('bad stuff happened'),
      );
    });
  });

  it('displays error in run row if experiment could not be fetched', async () => {
    mockNRuns(1, {
      experiment_id: 'test-experiment-id',
    });
    listExperimentsSpy.mockRejectedValue(new Error('bad stuff happened'));
    const props = generateProps();

    await renderRunList(props);
    await waitFor(() => {
      expect(listRunsSpy).toHaveBeenCalled();
      expect(listExperimentsSpy).toHaveBeenCalled();
    });

    await waitFor(() => {
      expect(getRunListState()?.runs[0].error).toEqual(
        'Failed to get associated experiment: bad stuff happened',
      );
    });
  });

  it('displays error in run row if it failed to parse (run list mask)', async () => {
    TestUtils.makeErrorResponseOnce(getRunSpy as any, 'bad stuff happened');
    TestUtils.makeErrorResponseOnce(getRunSpy as any, 'bad stuff happened');
    const props = generateProps();
    props.runIdListMask = ['testrun1'];
    await renderRunList(props);
    await waitFor(() => {
      // won't call listRuns if specific run id is provided
      expect(listRunsSpy).toHaveBeenCalledTimes(0);
      expect(getRunSpy).toHaveBeenCalledWith('testrun1');
    });

    await waitFor(() => {
      expect(getRunListState()?.runs[0].error).toEqual('bad stuff happened');
    });
  });

  it('shows run time for each run', async () => {
    mockNRuns(1, {
      created_at: new Date(2018, 10, 10, 10, 10, 10),
      finished_at: new Date(2018, 10, 10, 11, 11, 11),
      state: V2RuntimeState.SUCCEEDED,
    });
    const props = generateProps();
    await renderRunList(props);
    await waitForRunListLoad();

    await screen.findByText('1:01:01');
  });

  it('loads runs for a given experiment id', async () => {
    mockNRuns(1, {});
    const props = generateProps();
    props.experimentIdMask = 'experiment1';
    await renderRunList(props);
    await waitForRunListLoad();
    listRunsSpy.mockClear();

    await callLoadRuns({});

    expect(props.onError).not.toHaveBeenCalled();
    expect(Apis.runServiceApiV2.listRuns).toHaveBeenLastCalledWith(
      undefined,
      'experiment1',
      undefined,
      undefined,
      undefined,
      undefined,
      true,
    );
  });

  it('loads runs for a given namespace', async () => {
    mockNRuns(1, {});
    const props = generateProps();
    props.namespaceMask = 'namespace1';
    await renderRunList(props);
    await waitForRunListLoad();
    listRunsSpy.mockClear();

    await callLoadRuns({});

    expect(props.onError).not.toHaveBeenCalled();
    expect(Apis.runServiceApiV2.listRuns).toHaveBeenLastCalledWith(
      'namespace1',
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      true,
    );
  });

  it('loads given list of runs only', async () => {
    mockNRuns(5, {});
    const props = generateProps();
    props.runIdListMask = ['run1', 'run2'];
    await renderRunList(props);
    await waitForRunMaskLoadForIds(['run1', 'run2']);
    getRunSpy.mockClear();
    listRunsSpy.mockClear();

    await callLoadRuns({});

    expect(props.onError).not.toHaveBeenCalled();
    expect(Apis.runServiceApiV2.listRuns).not.toHaveBeenCalled();
    expect(Apis.runServiceApiV2.getRun).toHaveBeenCalledWith('run1');
    expect(Apis.runServiceApiV2.getRun).toHaveBeenCalledWith('run2');
  });

  it('loads given and filtered list of runs only', async () => {
    mockNRuns(5, {});
    const props = generateProps();
    props.runIdListMask = ['filterRun1', 'filterRun2', 'notincluded'];
    await renderRunList(props);
    await waitForRunMaskLoadForIds(['filterRun1', 'filterRun2', 'notincluded']);
    getRunSpy.mockClear();
    listRunsSpy.mockClear();

    await callLoadRuns({
      filter: encodeURIComponent(
        JSON.stringify({
          predicates: [
            {
              key: 'name',
              operation: V2PredicateOperation.IS_SUBSTRING,
              string_value: 'filterRun',
            },
          ],
        } as V2Filter),
      ),
    });

    await waitFor(() => {
      expect(getRunListState()?.runs).toMatchObject([
        {
          run: { display_name: 'run with id: filterRun1', run_id: 'filterRun1' },
        },
        {
          run: { display_name: 'run with id: filterRun2', run_id: 'filterRun2' },
        },
      ]);
    });
  });

  it('loads given and filtered list of runs only through multiple filters', async () => {
    mockNRuns(5, {});
    const props = generateProps();
    props.runIdListMask = ['filterRun1', 'filterRun2', 'notincluded1'];
    await renderRunList(props);
    await waitForRunMaskLoadForIds(['filterRun1', 'filterRun2', 'notincluded1']);
    getRunSpy.mockClear();
    listRunsSpy.mockClear();

    await callLoadRuns({
      filter: encodeURIComponent(
        JSON.stringify({
          predicates: [
            {
              key: 'name',
              operation: V2PredicateOperation.IS_SUBSTRING,
              string_value: 'filterRun',
            },
            { key: 'name', operation: V2PredicateOperation.IS_SUBSTRING, string_value: '1' },
          ],
        } as V2Filter),
      ),
    });

    await waitFor(() => {
      expect(getRunListState()?.runs).toMatchObject([
        {
          run: { display_name: 'run with id: filterRun1', run_id: 'filterRun1' },
        },
      ]);
    });
  });

  it('shows pipeline version name', async () => {
    mockNRuns(1, {
      pipeline_version_reference: {
        pipeline_id: 'testpipeline1',
        pipeline_version_id: 'testversion1',
      },
    });
    const props = generateProps();
    await renderRunList(props);

    await waitFor(() => {
      expect(listRunsSpy).toHaveBeenCalled();
      expect(getPipelineVersionSpy).toHaveBeenCalled();
    });

    await screen.findByText('some pipeline version');
  });

  it('dedupes pipeline version lookups by unique pipeline/version id instead of one call per run', async () => {
    const sharedPipelineId = 'shared-pipeline';
    const sharedVersionId = 'shared-version';
    listRunsSpy.mockResolvedValue({
      runs: [
        {
          run_id: 'run1',
          display_name: 'run with id: run1',
          pipeline_version_reference: {
            pipeline_id: sharedPipelineId,
            pipeline_version_id: sharedVersionId,
          },
          state: V2RuntimeState.SUCCEEDED,
        },
        {
          run_id: 'run2',
          display_name: 'run with id: run2',
          pipeline_version_reference: {
            pipeline_id: sharedPipelineId,
            pipeline_version_id: sharedVersionId,
          },
          state: V2RuntimeState.SUCCEEDED,
        },
      ] as V2Run[],
    });
    getPipelineVersionSpy.mockResolvedValue({
      pipeline_id: sharedPipelineId,
      pipeline_version_id: sharedVersionId,
      display_name: 'shared pipeline version',
    } as any);

    const props = generateProps();
    await renderRunList(props);
    await waitForRunListLoad();

    expect(screen.getAllByText('shared pipeline version')).toHaveLength(2);

    // A superseded Strict Mode load stops before enrichment; the current load
    // fetches this shared version once for both rows.
    expect(getPipelineVersionSpy).toHaveBeenCalledTimes(1);
    expect(getPipelineVersionSpy).toHaveBeenCalledWith(sharedPipelineId, sharedVersionId);
    expect(listPipelineVersionsSpy).not.toHaveBeenCalled();
  });

  it('surfaces the original error when the pipeline version lookup fails', async () => {
    listRunsSpy.mockResolvedValue({
      runs: [
        {
          run_id: 'run1',
          display_name: 'run with id: run1',
          pipeline_version_reference: {
            pipeline_id: 'test-pipeline-id',
            pipeline_version_id: 'test-version-id',
          },
          state: V2RuntimeState.SUCCEEDED,
        },
      ] as V2Run[],
    });
    TestUtils.makeErrorResponse(getPipelineVersionSpy as any, 'User not authorized');

    const props = generateProps();
    await renderRunList(props);
    await waitFor(() => {
      expect(getPipelineVersionSpy).toHaveBeenCalled();
    });

    await waitFor(() => {
      expect(getRunListState()?.runs[0].error).toEqual(
        'Failed to get associated pipeline version: User not authorized',
      );
    });
  });

  // TODO(jlyaoyuli): add back this test (show recurring run config)
  // after the recurring run v2 API integration

  it.each([false, true])(
    'keeps column headers aligned with row values when hideExperimentColumn=%s',
    async (hideExperimentColumn) => {
      mockNRuns(1, {
        experiment_id: 'test-experiment-id',
        created_at: '2019-01-02T12:34:56Z',
      });
      listExperimentsSpy.mockResolvedValue({
        experiments: [{ experiment_id: 'test-experiment-id', display_name: 'test experiment' }],
      });
      await renderRunList({ ...generateProps(), hideExperimentColumn, disableSelection: true });
      await screen.findByText('some pipeline version');

      const headers = screen.getAllByRole('columnheader').map((header) => header.textContent);
      expect(headers).toEqual([
        'Run',
        'Status',
        'Pipeline version',
        ...(hideExperimentColumn ? [] : ['Experiment']),
        'Duration',
        'Recurring run',
        'Started',
      ]);
      const cells = within(screen.getByTestId('table-row')).getAllByRole('cell');
      expect(cells[headers.indexOf('Run')]).toHaveTextContent('run with id: testrun1');
      expect(cells[headers.indexOf('Pipeline version')]).toHaveTextContent('some pipeline version');
      if (!hideExperimentColumn) {
        expect(cells[headers.indexOf('Experiment')]).toHaveTextContent('test experiment');
      }
      expect(cells[headers.indexOf('Started')]).toHaveTextContent('1/2/2019, 12:34:56 PM');
    },
  );

  it('shows experiment name', async () => {
    mockNRuns(1, {
      experiment_id: 'test-experiment-id',
    });
    listExperimentsSpy.mockImplementation(() => ({
      experiments: [
        {
          experiment_id: 'test-experiment-id',
          display_name: 'test experiment',
        },
      ],
    }));
    const props = generateProps();
    await renderRunList(props);
    await waitFor(() => {
      expect(listRunsSpy).toHaveBeenCalled();
      expect(listExperimentsSpy).toHaveBeenCalled();
    });

    expect(screen.getByText('test experiment')).toBeInTheDocument();
  });

  it('hides experiment name if instructed', async () => {
    mockNRuns(1, {
      experiment_id: 'test-experiment-id',
    });
    listExperimentsSpy.mockImplementationOnce(() => ({ experiments: [] }));
    const props = generateProps();
    props.hideExperimentColumn = true;
    await renderRunList(props);
    await waitFor(() => {
      expect(listRunsSpy).toHaveBeenCalled();
      expect(listExperimentsSpy).not.toHaveBeenCalled();
    });

    expect(screen.queryByText('test experiment')).toBeNull();
  });

  it('renders run name as link to its details page', () => {
    const instance = createRunListInstance();
    renderRenderer(instance._nameCustomRenderer({ value: 'test run', id: 'run-id' }));
    const link = screen.getByTestId('run-name-link');
    expect(link).toHaveTextContent('test run');
    expect(link).toHaveAttribute('href', '/runs/details/run-id');
  });

  it('renders pipeline name as link to its details page', () => {
    const instance = createRunListInstance();
    renderRenderer(
      instance._pipelineVersionCustomRenderer({
        id: 'run-id',
        value: { displayName: 'test pipeline', pipelineId: 'pipeline-id', usePlaceholder: false },
      }),
    );
    const link = screen.getByText('test pipeline');
    expect(link).toHaveAttribute('href', '/pipelines/details/pipeline-id');
  });

  it('handles no pipeline id given', () => {
    const instance = createRunListInstance();
    renderRenderer(
      instance._pipelineVersionCustomRenderer({
        id: 'run-id',
        value: { displayName: 'test pipeline', usePlaceholder: false },
      }),
    );
    expect(screen.getByText('-')).toBeInTheDocument();
  });

  it('shows "View pipeline" button if pipeline is embedded in run', () => {
    const instance = createRunListInstance();
    renderRenderer(
      instance._pipelineVersionCustomRenderer({
        id: 'run-id',
        value: { displayName: 'test pipeline', pipelineId: 'pipeline-id', usePlaceholder: true },
      }),
    );
    const link = screen.getByText('Inline definition');
    expect(link).toHaveAttribute('href', expect.stringContaining('/pipelines/details/'));
  });

  it('handles no pipeline name', () => {
    const instance = createRunListInstance();
    renderRenderer(
      instance._pipelineVersionCustomRenderer({
        id: 'run-id',
        value: { /* no displayName */ usePlaceholder: true },
      }),
    );
    const link = screen.getByText('Inline definition');
    expect(link).toHaveAttribute('href', expect.stringContaining('/pipelines/details/'));
  });

  it('renders pipeline name as link to its details page', () => {
    const instance = createRunListInstance();
    renderRenderer(
      instance._recurringRunCustomRenderer({
        id: 'run-id',
        value: { id: 'recurring-run-id' },
      }),
    );
    const link = screen.getByText('[View config]');
    expect(link).toHaveAttribute('href', '/recurringrun/details/recurring-run-id');
  });

  it('renders experiment name as link to its details page', () => {
    const instance = createRunListInstance();
    renderRenderer(
      instance._experimentCustomRenderer({
        id: 'run-id',
        value: { displayName: 'test experiment', id: 'experiment-id' },
      }),
    );
    const link = screen.getByText('test experiment');
    expect(link).toHaveAttribute('href', '/experiments/details/experiment-id');
  });

  it('encodes raw experiment identifiers in displayed links', () => {
    const instance = createRunListInstance();
    renderRenderer(
      instance._experimentCustomRenderer({
        id: 'run-id',
        value: { displayName: 'encoded experiment', id: 'experiment/100%' },
      }),
    );
    expect(screen.getByRole('link', { name: 'encoded experiment' })).toHaveAttribute(
      'href',
      '/experiments/details/experiment%2F100%25',
    );
  });

  it('renders no experiment name', () => {
    const instance = createRunListInstance();
    renderRenderer(
      instance._experimentCustomRenderer({
        id: 'run-id',
        value: { /* no displayName */ id: 'experiment-id' },
      }),
    );
    const link = screen.getByRole('link', { name: '' });
    expect(link).toHaveAttribute('href', '/experiments/details/experiment-id');
    expect(link).toHaveTextContent('');
  });

  it('renders status by name', () => {
    const instance = createRunListInstance();
    renderRenderer(
      instance._statusCustomRenderer({
        value: V2RuntimeState.SUCCEEDED,
        id: 'run-id',
      }),
    );
    expect(screen.getByText('Succeeded')).toBeVisible();
  });

  it('renders pipeline version name as link to its details page', () => {
    const instance = createRunListInstance();
    renderRenderer(
      instance._pipelineVersionCustomRenderer({
        id: 'run-id',
        value: {
          displayName: 'test pipeline version',
          pipelineId: 'pipeline-id',
          usePlaceholder: false,
          versionId: 'version-id',
        },
      }),
    );
    const link = screen.getByText('test pipeline version');
    expect(link).toHaveAttribute('href', '/pipelines/details/pipeline-id/version/version-id');
  });
});
