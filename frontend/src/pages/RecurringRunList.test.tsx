/*
 * Copyright 2021 Arrikto Inc.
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
vi.mock('src/components/shell/ThemeProvider', () => ({
  useTheme: () => ({ themeClassName: 'kfp-theme' }),
}));

import { act, render } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { vi } from 'vitest';
import { produce } from 'immer';
import { range } from 'lodash';
import * as Utils from 'src/lib/Utils';
import TestUtils from 'src/TestUtils';
import { Apis, JobSortKeys, ListRequest } from 'src/lib/Apis';
import RecurringRunList, {
  RecurringRunListProps,
  getScheduleTimes,
  getScheduleStatus,
} from './RecurringRunList';
import { V2RecurringRun, V2RecurringRunStatus } from 'src/apisv2/recurringrun';

let lastCustomTableProps: any = null;

vi.mock('src/components/CustomTable', () => {
  return {
    __esModule: true,
    Column: {},
    Row: {},
    CustomRendererProps: {},
    default: function MockCustomTable(props: any) {
      const { ref, ...tableProps } = props;
      lastCustomTableProps = tableProps;
      React.useImperativeHandle(ref, () => ({
        reload: async () => {
          const sortBy = tableProps.initialSortColumn ? `${tableProps.initialSortColumn} desc` : '';
          return tableProps.reload({
            pageToken: '',
            pageSize: 10,
            sortBy,
            filter: '',
          });
        },
      }));
      return <div data-testid='custom-table' />;
    },
  };
});

describe('RecurringRunList', () => {
  let recurringRunListRef: React.RefObject<RecurringRunList> | null = null;

  const onErrorSpy = vi.fn();
  const listRecurringRunsSpy = vi.spyOn(Apis.recurringRunServiceApi, 'listRecurringRuns');
  const getRecurringRunSpy = vi.spyOn(Apis.recurringRunServiceApi, 'getRecurringRun');
  const listExperimentsSpy = vi.spyOn(Apis.experimentServiceApiV2, 'listExperiments');
  const formatDateStringSpy = vi.spyOn(Utils, 'formatDateString');

  function generateProps(): RecurringRunListProps {
    return {
      navigate: vi.fn(),
      location: { search: '' } as any,
      params: {},
      onError: onErrorSpy,
      refreshCount: 1,
    };
  }

  function renderRecurringRunList(propsPatch: Partial<RecurringRunListProps> = {}): void {
    recurringRunListRef = React.createRef<RecurringRunList>();
    const props = { ...generateProps(), ...propsPatch } as RecurringRunListProps;
    render(
      <MemoryRouter>
        <RecurringRunList ref={recurringRunListRef} {...props} />
      </MemoryRouter>,
    );
  }

  async function loadRecurringRuns(request: ListRequest = {}): Promise<void> {
    await act(async () => {
      await (recurringRunListRef!.current as any)._loadRecurringRuns(request);
    });
  }

  function mockNRecurringRuns(n: number, recurringRunTemplate: Partial<V2RecurringRun>): void {
    getRecurringRunSpy.mockImplementation((id) =>
      Promise.resolve(
        produce(recurringRunTemplate, (draft) => {
          draft.recurring_run_id = id;
          draft.display_name = 'recurring run with id: ' + id;
        }),
      ),
    );

    listRecurringRunsSpy.mockImplementation(() =>
      Promise.resolve({
        recurringRuns: range(1, n + 1).map((i) =>
          produce(recurringRunTemplate as Partial<V2RecurringRun>, (draft) => {
            draft.recurring_run_id = 'testrecurringrun' + i;
            draft.display_name = 'recurring run with id: testrecurringrun' + i;
          }),
        ) as V2RecurringRun[],
      }),
    );

    listExperimentsSpy.mockResolvedValue({ experiments: [] });
  }

  function getInstance(): RecurringRunList {
    if (!recurringRunListRef?.current) {
      throw new Error('RecurringRunList instance not available');
    }
    return recurringRunListRef.current;
  }

  beforeEach(() => {
    formatDateStringSpy.mockImplementation((date?: Date) => {
      return date ? '1/2/2019, 12:34:56 PM' : '-';
    });
    onErrorSpy.mockClear();
    listRecurringRunsSpy.mockReset();
    getRecurringRunSpy.mockReset();
    listExperimentsSpy.mockReset();
    lastCustomTableProps = null;
  });

  afterEach(() => {
    recurringRunListRef = null;
    vi.resetAllMocks();
  });

  it('renders the empty experience', () => {
    renderRecurringRunList();
    expect(lastCustomTableProps.rows).toEqual([]);
    expect(lastCustomTableProps.emptyMessage).toBe('No available recurring runs found.');
  });

  it('loads one recurring run', async () => {
    mockNRecurringRuns(1, {});
    const props = generateProps();
    renderRecurringRunList(props);
    await loadRecurringRuns({});

    expect(listRecurringRunsSpy).toHaveBeenLastCalledWith(
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
    );
    expect(props.onError).not.toHaveBeenCalled();
    expect(lastCustomTableProps.rows).toEqual([
      {
        error: undefined,
        id: 'testrecurringrun1',
        otherFields: [
          'recurring run with id: testrecurringrun1',
          undefined,
          undefined,
          '-',
          '-',
          '-',
          undefined,
          '-',
        ],
      },
    ]);
  });

  it('reloads the recurring run when refresh is called', async () => {
    mockNRecurringRuns(0, {});
    renderRecurringRunList();
    await loadRecurringRuns({});
    listRecurringRunsSpy.mockClear();

    await act(async () => {
      await getInstance().refresh();
    });

    expect(listRecurringRunsSpy).toHaveBeenCalledTimes(1);
    expect(listRecurringRunsSpy).toHaveBeenLastCalledWith(
      '',
      10,
      JobSortKeys.CREATED_AT + ' desc',
      undefined,
      '',
      undefined,
    );
    expect(onErrorSpy).not.toHaveBeenCalled();
  });

  it('loads multiple recurring runs', async () => {
    mockNRecurringRuns(5, {});
    const props = generateProps();
    renderRecurringRunList(props);
    await loadRecurringRuns({});

    expect(props.onError).not.toHaveBeenCalled();
    expect(lastCustomTableProps.rows).toHaveLength(5);
  });

  it('calls error callback when loading recurring runs fails', async () => {
    mockNRecurringRuns(1, {});
    const props = generateProps();
    renderRecurringRunList(props);
    await loadRecurringRuns({});
    TestUtils.makeErrorResponseOnce(listRecurringRunsSpy as any, 'bad stuff happened');
    await act(async () => getInstance().refresh());
    expect(lastCustomTableProps.rows[0]?.id).toBe('testrecurringrun1');

    expect(props.onError).toHaveBeenLastCalledWith(
      'Error: failed to fetch recurring runs.',
      new Error('bad stuff happened'),
    );
  });

  it('loads recurring runs for a given experiment id', async () => {
    mockNRecurringRuns(1, {});
    const props = generateProps();
    props.experimentIdMask = 'experiment1';
    renderRecurringRunList(props);
    await loadRecurringRuns({});

    expect(props.onError).not.toHaveBeenCalled();
    expect(listRecurringRunsSpy).toHaveBeenLastCalledWith(
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      'experiment1',
    );
  });

  it('loads recurring runs for a given namespace', async () => {
    mockNRecurringRuns(1, {});
    const props = generateProps();
    props.namespaceMask = 'namespace1';
    renderRecurringRunList(props);
    await loadRecurringRuns({});

    expect(props.onError).not.toHaveBeenCalled();
    expect(listRecurringRunsSpy).toHaveBeenLastCalledWith(
      undefined,
      undefined,
      undefined,
      'namespace1',
      undefined,
      undefined,
    );
  });

  it('loads given list of recurring runs only', async () => {
    mockNRecurringRuns(5, {});
    const props = generateProps();
    props.recurringRunIdListMask = ['recurring run1', 'recurring run2'];
    renderRecurringRunList(props);
    await loadRecurringRuns({});

    expect(props.onError).not.toHaveBeenCalled();
    expect(listRecurringRunsSpy).not.toHaveBeenCalled();
    expect(getRecurringRunSpy).toHaveBeenCalledTimes(2);
    expect(getRecurringRunSpy).toHaveBeenCalledWith('recurring run1');
    expect(getRecurringRunSpy).toHaveBeenCalledWith('recurring run2');
  });

  it('shows recurring run status', async () => {
    mockNRecurringRuns(1, { status: V2RecurringRunStatus.ENABLED });
    const props = generateProps();
    renderRecurringRunList(props);
    await loadRecurringRuns({});

    expect(props.onError).not.toHaveBeenCalled();
    expect(lastCustomTableProps.rows[0].otherFields[1]).toBe(V2RecurringRunStatus.ENABLED);
  });

  it('shows trigger periodic', async () => {
    mockNRecurringRuns(1, {
      trigger: { periodic_schedule: { interval_second: '3600' } },
    });
    const props = generateProps();
    renderRecurringRunList(props);
    await loadRecurringRuns({});

    expect(props.onError).not.toHaveBeenCalled();
    expect(lastCustomTableProps.rows[0].otherFields[2]).toEqual({
      periodic_schedule: { interval_second: '3600' },
    });
  });

  it('shows trigger cron', async () => {
    mockNRecurringRuns(1, {
      trigger: { cron_schedule: { cron: '0 * * * * ?' } },
    });
    const props = generateProps();
    renderRecurringRunList(props);
    await loadRecurringRuns({});

    expect(props.onError).not.toHaveBeenCalled();
    expect(lastCustomTableProps.rows[0].otherFields[2]).toEqual({
      cron_schedule: { cron: '0 * * * * ?' },
    });
  });

  it('shows experiment name', async () => {
    mockNRecurringRuns(1, {
      experiment_id: 'test-experiment-id',
    });
    listExperimentsSpy.mockResolvedValueOnce({
      experiments: [
        {
          experiment_id: 'test-experiment-id',
          display_name: 'test experiment',
        },
      ],
    });
    const props = generateProps();
    renderRecurringRunList(props);
    await loadRecurringRuns({});

    expect(props.onError).not.toHaveBeenCalled();
    expect(lastCustomTableProps.rows[0].otherFields[6]).toEqual({
      displayName: 'test experiment',
      id: 'test-experiment-id',
    });
  });

  it('hides experiment name if instructed', async () => {
    mockNRecurringRuns(1, {
      experiment_id: 'test-experiment-id',
    });
    listExperimentsSpy.mockResolvedValueOnce({
      experiments: [
        {
          experiment_id: 'test-experiment-id',
          display_name: 'test experiment',
        },
      ],
    });
    const props = generateProps();
    props.hideExperimentColumn = true;
    renderRecurringRunList(props);
    await loadRecurringRuns({});

    expect(props.onError).not.toHaveBeenCalled();
    expect(lastCustomTableProps.columns.map((column: any) => column.label)).not.toContain(
      'Experiment',
    );
    expect(lastCustomTableProps.rows[0].otherFields).toHaveLength(7);
  });

  it('renders recurring run trigger in seconds', () => {
    renderRecurringRunList();
    const { getByText } = render(
      getInstance()._triggerCustomRenderer({
        value: { periodic_schedule: { interval_second: '42' } },
        id: 'recurring run-id',
      }),
    );
    expect(getByText('Every 42 seconds')).toBeInTheDocument();
  });

  it('renders recurring run trigger in minutes', () => {
    renderRecurringRunList();
    const { getByText } = render(
      getInstance()._triggerCustomRenderer({
        value: { periodic_schedule: { interval_second: '120' } },
        id: 'recurring run-id',
      }),
    );
    expect(getByText('Every 2 minutes')).toBeInTheDocument();
  });

  it('renders recurring run trigger in hours', () => {
    renderRecurringRunList();
    const { getByText } = render(
      getInstance()._triggerCustomRenderer({
        value: { periodic_schedule: { interval_second: '7200' } },
        id: 'recurring run-id',
      }),
    );
    expect(getByText('Every 2 hours')).toBeInTheDocument();
  });

  it('renders recurring run trigger in days', () => {
    renderRecurringRunList();
    const { getByText } = render(
      getInstance()._triggerCustomRenderer({
        value: { periodic_schedule: { interval_second: '86400' } },
        id: 'recurring run-id',
      }),
    );
    expect(getByText('Every day')).toBeInTheDocument();
  });

  it('renders recurring run trigger as cron', () => {
    renderRecurringRunList();
    const { getByText } = render(
      getInstance()._triggerCustomRenderer({
        value: { cron_schedule: { cron: '0 * * * * ?' } },
        id: 'recurring run-id',
      }),
    );
    expect(getByText('Every minute (scheduler time)')).toBeInTheDocument();
  });

  it.each([
    [V2RecurringRunStatus.ENABLED, true],
    [V2RecurringRunStatus.DISABLED, false],
  ])('renders a controlled schedule switch for %s', (status, checked) => {
    renderRecurringRunList();
    const view = render(
      getInstance()._statusCustomRenderer({ value: status, id: 'recurring run-id' }),
    );
    expect(
      view.getByText(status === V2RecurringRunStatus.ENABLED ? 'Enabled' : 'Disabled'),
    ).toBeVisible();
    expect(view.getByRole('switch', { name: 'Enable schedule recurring run-id' })).toHaveAttribute(
      'aria-checked',
      String(checked),
    );
  });

  it('shows an unknown status without enabling its mutation control', () => {
    renderRecurringRunList();
    const view = render(
      getInstance()._statusCustomRenderer({ value: 'Unknown Status', id: 'recurring run-id' }),
    );
    expect(view.getByText('Unknown')).toBeVisible();
    expect(view.getByRole('switch')).toHaveAttribute('aria-disabled', 'true');
  });

  it('shows start time and end time when configured (periodic)', async () => {
    const startTime = new Date('2025-01-01T00:00:00Z');
    const endTime = new Date('2025-12-31T23:59:59Z');
    mockNRecurringRuns(1, {
      trigger: {
        periodic_schedule: {
          interval_second: '3600',
          start_time: startTime,
          end_time: endTime,
        },
      },
    });
    renderRecurringRunList();
    await loadRecurringRuns({});

    expect(formatDateStringSpy.mock.calls.slice(0, 2)).toEqual([[startTime], [endTime]]);
    expect(lastCustomTableProps.rows[0].otherFields[3]).toBe('1/2/2019, 12:34:56 PM');
    expect(lastCustomTableProps.rows[0].otherFields[4]).toBe('1/2/2019, 12:34:56 PM');
  });

  it('shows start time and end time when configured (cron)', async () => {
    const startTime = new Date('2025-01-01T00:00:00Z');
    const endTime = new Date('2025-12-31T23:59:59Z');
    mockNRecurringRuns(1, {
      trigger: {
        cron_schedule: {
          cron: '0 * * * * ?',
          start_time: startTime,
          end_time: endTime,
        },
      },
    });
    renderRecurringRunList();
    await loadRecurringRuns({});

    expect(formatDateStringSpy.mock.calls.slice(0, 2)).toEqual([[startTime], [endTime]]);
    expect(lastCustomTableProps.rows[0].otherFields[3]).toBe('1/2/2019, 12:34:56 PM');
    expect(lastCustomTableProps.rows[0].otherFields[4]).toBe('1/2/2019, 12:34:56 PM');
  });

  it('shows dash for missing start time and end time', async () => {
    mockNRecurringRuns(1, {
      trigger: { periodic_schedule: { interval_second: '3600' } },
    });
    renderRecurringRunList();
    await loadRecurringRuns({});

    expect(lastCustomTableProps.rows[0].otherFields[3]).toBe('-');
    expect(lastCustomTableProps.rows[0].otherFields[4]).toBe('-');
  });

  it('getScheduleTimes extracts from cron_schedule', () => {
    const startTime = new Date('2025-01-01T00:00:00Z');
    const endTime = new Date('2025-12-31T23:59:59Z');
    const result = getScheduleTimes({
      cron_schedule: { cron: '0 * * * *', start_time: startTime, end_time: endTime },
    });
    expect(result).toEqual({ startTime, endTime });
  });

  it('getScheduleTimes extracts from periodic_schedule', () => {
    const startTime = new Date('2025-06-01T00:00:00Z');
    const result = getScheduleTimes({
      periodic_schedule: { interval_second: '60', start_time: startTime },
    });
    expect(result).toEqual({ startTime, endTime: undefined });
  });

  it('getScheduleTimes returns undefined for no trigger', () => {
    expect(getScheduleTimes(undefined)).toEqual({ startTime: undefined, endTime: undefined });
  });

  it('getScheduleStatus returns Disabled for disabled runs', () => {
    expect(
      getScheduleStatus({
        status: V2RecurringRunStatus.DISABLED,
        trigger: { periodic_schedule: { start_time: new Date('2020-01-01') } },
      }),
    ).toBe('Disabled');
  });

  it('getScheduleStatus returns dash for unknown/missing status', () => {
    expect(getScheduleStatus({ recurring_run_id: 'err-row' } as V2RecurringRun)).toBe('-');
  });

  it('getScheduleStatus returns Active for enabled run with no schedule times', () => {
    expect(
      getScheduleStatus({
        status: V2RecurringRunStatus.ENABLED,
      }),
    ).toBe('Active');
  });

  it('getScheduleStatus returns Active for enabled run within schedule window', () => {
    expect(
      getScheduleStatus({
        status: V2RecurringRunStatus.ENABLED,
        trigger: {
          periodic_schedule: {
            start_time: new Date('2020-01-01'),
            end_time: new Date('2099-12-31'),
          },
        },
      }),
    ).toBe('Active');
  });

  it('getScheduleStatus returns Scheduled for enabled run with future start_time', () => {
    expect(
      getScheduleStatus({
        status: V2RecurringRunStatus.ENABLED,
        trigger: {
          cron_schedule: {
            cron: '0 * * * *',
            start_time: new Date('2099-01-01'),
          },
        },
      }),
    ).toBe('Scheduled');
  });

  it('getScheduleStatus returns Expired for enabled run with past end_time', () => {
    expect(
      getScheduleStatus({
        status: V2RecurringRunStatus.ENABLED,
        trigger: {
          periodic_schedule: {
            start_time: new Date('2020-01-01'),
            end_time: new Date('2020-12-31'),
          },
        },
      }),
    ).toBe('Expired');
  });

  it('renders schedule status Active', () => {
    renderRecurringRunList();
    const { getByText } = render(
      getInstance()._scheduleStatusCustomRenderer({
        value: 'Active',
        id: 'recurring run-id',
      }),
    );
    expect(getByText('Active')).toHaveAttribute('data-status', 'Active');
  });

  it('renders schedule status Scheduled', () => {
    renderRecurringRunList();
    const { getByText } = render(
      getInstance()._scheduleStatusCustomRenderer({
        value: 'Scheduled',
        id: 'recurring run-id',
      }),
    );
    expect(getByText('Scheduled')).toHaveAttribute('data-status', 'Scheduled');
  });

  it('renders schedule status Expired', () => {
    renderRecurringRunList();
    const { getByText } = render(
      getInstance()._scheduleStatusCustomRenderer({
        value: 'Expired',
        id: 'recurring run-id',
      }),
    );
    expect(getByText('Expired')).toHaveAttribute('data-status', 'Expired');
  });

  it('renders schedule status Disabled', () => {
    renderRecurringRunList();
    const { getByText } = render(
      getInstance()._scheduleStatusCustomRenderer({
        value: 'Disabled',
        id: 'recurring run-id',
      }),
    );
    expect(getByText('Disabled')).toHaveAttribute('data-status', 'Disabled');
  });
});
