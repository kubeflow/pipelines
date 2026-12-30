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

import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { onlineManager } from '@tanstack/react-query';
import { dump, loadAll } from 'js-yaml';
import {
  ArtifactArtifactType,
  PipelineTaskTaskPodType,
  PipelineTaskTaskState,
  PipelineTaskTaskType,
  V2PipelineTask,
} from 'src/apisv2/run';
import {
  getDriverLogsInfo,
  getDriverLogUri,
  getTaskDetailsFields,
  getLogsInfo,
  LOGS_BANNER_ADDITIONAL_INFO,
  LOGS_BANNER_MESSAGE,
  LIFECYCLE_ENDED_MESSAGE,
  LIFECYCLE_FAILURE_MESSAGE,
  LIFECYCLE_STATUS_ENDED_MESSAGE,
  LIFECYCLE_STATUS_MESSAGE,
  LIFECYCLE_WARNING_MESSAGE,
  LOGS_DETAILS,
  RuntimeNodeDetailsV2,
} from 'src/components/tabs/RuntimeNodeDetailsV2';
import v2PvcYamlString from 'src/data/test/create_mount_delete_dynamic_pvc.yaml?raw';
import { Apis, RateLimitError } from 'src/lib/Apis';
import { BuildInfoContext } from 'src/lib/BuildInfo';
import { LIVE_LOG_RECONNECT_MS, LIVE_LOG_RENDER_MS } from 'src/hooks/useLiveTaskLog';
import { OutputArtifactLoader } from 'src/lib/OutputArtifactLoader';
import { getNodeRuntimeInfo } from 'src/lib/v2/DynamicFlow';
import * as WorkflowUtils from 'src/lib/v2/WorkflowUtils';
import { testBestPractices } from 'src/TestUtils';
import { CommonTestWrapper } from 'src/TestWrapper';
import { PlotType } from 'src/components/viewers/Viewer';
import datasetPreview from '../../../mock-backend/data/v2/artifact-previews/dataset.json';

const V2_PVC_TEMPLATE_STRING = dump({
  pipeline_spec: loadAll(v2PvcYamlString)[0],
  platform_spec: loadAll(v2PvcYamlString)[1],
});

testBestPractices();

describe('RuntimeNodeDetailsV2', () => {
  const TEST_RUN_ID = 'test-run-id';
  const TEST_TASK_ID = 'test-task-id';
  const TEST_POD_NAME = 'test-pod-name';
  const TEST_NAMESPACE = 'kubeflow';
  const TEST_LOG_VIEW_ID = 'logs-view-window';

  afterEach(() => vi.useRealTimers());

  const executionElement = {
    data: { label: 'preprocess' },
    id: 'task.preprocess',
    position: { x: 100, y: 100 },
    type: 'EXECUTION',
  } as const;

  function createTask(overrides: Partial<V2PipelineTask> = {}): V2PipelineTask {
    return {
      task_id: TEST_TASK_ID,
      run_id: TEST_RUN_ID,
      name: 'preprocess',
      display_name: 'Preprocess',
      type: PipelineTaskTaskType.RUNTIME,
      state: PipelineTaskTaskState.SUCCEEDED,
      create_time: new Date('2026-08-11T12:00:00Z'),
      pods: [{ name: TEST_POD_NAME, type: PipelineTaskTaskPodType.EXECUTOR }],
      ...overrides,
    };
  }

  function taskView(task: V2PipelineTask, extraProps: Record<string, unknown> = {}) {
    return (
      <CommonTestWrapper>
        <RuntimeNodeDetailsV2
          layers={['root']}
          runId={TEST_RUN_ID}
          element={executionElement}
          elementRuntimeInfo={{ task }}
          namespace={TEST_NAMESPACE}
          {...extraProps}
        />
      </CommonTestWrapper>
    );
  }

  function renderTask(task: V2PipelineTask, extraProps: Record<string, unknown> = {}) {
    return render(taskView(task, extraProps));
  }

  describe('Log viewer', () => {
    const driverLogUri = 's3://pipeline-root/driver-logs.txt';

    beforeEach(() => {
      // AutoSizer measures its parent after ResizeObserver reports a viewport.
      vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockReturnValue(
        new DOMRect(0, 0, 800, 600),
      );
      vi.stubGlobal(
        'ResizeObserver',
        class {
          constructor(private callback: ResizeObserverCallback) {}
          observe() {
            this.callback([], this as unknown as ResizeObserver);
          }
          unobserve() {}
          disconnect() {}
        },
      );
    });

    afterEach(() => vi.unstubAllGlobals());

    function createSystemLogsTask(
      uri: unknown = driverLogUri,
      overrides: Partial<V2PipelineTask> = {},
    ): V2PipelineTask {
      return createTask({
        status_metadata: { custom_properties: { driver_logs_uri: uri as object } },
        ...overrides,
      });
    }

    it('derives the driver log URI only from a non-empty string property', () => {
      expect(getDriverLogUri(createSystemLogsTask())).toBe(driverLogUri);
      expect(getDriverLogUri(createSystemLogsTask(''))).toBeUndefined();
      expect(getDriverLogUri(createSystemLogsTask(42))).toBeUndefined();
      expect(getDriverLogUri(createTask())).toBeUndefined();
      expect(getDriverLogUri(undefined)).toBeUndefined();
    });

    it('reports system logs with the same keys as pod logs', async () => {
      const readFileSpy = vi
        .spyOn(Apis, 'readFile')
        .mockResolvedValueOnce('driver logs')
        .mockRejectedValueOnce(new Error('storage temporarily unavailable'));

      expect(await getDriverLogsInfo(driverLogUri, TEST_NAMESPACE)).toEqual(
        new Map([[LOGS_DETAILS, 'driver logs']]),
      );
      expect(await getDriverLogsInfo(driverLogUri, TEST_NAMESPACE)).toEqual(
        new Map([
          [LOGS_BANNER_MESSAGE, 'Failed to retrieve system logs.'],
          [LOGS_BANNER_ADDITIONAL_INFO, 'Error response: storage temporarily unavailable'],
        ]),
      );
      expect(readFileSpy).toHaveBeenCalledTimes(2);
    });

    it.each([PipelineTaskTaskState.SUCCEEDED, PipelineTaskTaskState.FAILED])(
      'retrieves driver logs for a %s task only after opening the tab',
      async (state) => {
        const readFileSpy = vi
          .spyOn(Apis, 'readFile')
          .mockResolvedValue('driver initialization\nfinished');
        const getPodLogsSpy = vi.spyOn(Apis, 'getPodLogs').mockResolvedValue('executor output');
        renderTask(
          createSystemLogsTask(driverLogUri, {
            state,
            status_metadata: {
              message: state === PipelineTaskTaskState.FAILED ? 'executor failed' : undefined,
              custom_properties: { driver_logs_uri: driverLogUri as unknown as object },
            },
          }),
        );

        expect(readFileSpy).not.toHaveBeenCalled();
        fireEvent.click(screen.getByRole('button', { name: 'Task Details', exact: true }));
        expect(readFileSpy).not.toHaveBeenCalled();
        fireEvent.click(screen.getByRole('button', { name: 'Logs', exact: true }));
        expect(await screen.findByText('executor output')).toBeVisible();
        expect(readFileSpy).not.toHaveBeenCalled();

        fireEvent.click(screen.getByRole('button', { name: 'System Logs', exact: true }));

        expect(await screen.findByText('driver initialization')).toBeVisible();
        expect(screen.getByText('finished')).toBeVisible();
        expect(screen.queryByText('executor output')).not.toBeInTheDocument();
        expect(readFileSpy).toHaveBeenCalledExactlyOnceWith({
          signal: expect.objectContaining({ aborted: false }),
          path: {
            bucket: 'pipeline-root',
            key: 'driver-logs.txt',
            keyEncoding: 'storage',
            source: 's3',
          },
          namespace: TEST_NAMESPACE,
        });
        expect(getPodLogsSpy).toHaveBeenCalledTimes(1);
      },
    );

    it.each([
      ['missing', undefined],
      ['null', null],
      ['number', 42],
      ['boolean', false],
      ['object', { uri: driverLogUri }],
      ['array', [driverLogUri]],
      ['empty', ''],
    ])('shows an unavailable state without requesting logs for a %s URI', async (_name, uri) => {
      const readFileSpy = vi.spyOn(Apis, 'readFile').mockResolvedValue('unused');
      const getPodLogsSpy = vi.spyOn(Apis, 'getPodLogs').mockResolvedValue('unused');
      renderTask(uri === undefined ? createTask() : createSystemLogsTask(uri));

      fireEvent.click(screen.getByRole('button', { name: 'System Logs', exact: true }));

      expect(await screen.findByText('System logs are not available yet.')).toBeVisible();
      expect(screen.queryByTestId(TEST_LOG_VIEW_ID)).not.toBeInTheDocument();
      expect(readFileSpy).not.toHaveBeenCalled();
      expect(getPodLogsSpy).not.toHaveBeenCalled();
    });

    it('shows artifact-fetch error details and recovers on Refresh without leaving System Logs', async () => {
      const readFileSpy = vi
        .spyOn(Apis, 'readFile')
        .mockRejectedValueOnce(new Error('storage temporarily unavailable'))
        .mockResolvedValueOnce('recovered system logs');
      const consoleErrorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
      renderTask(createSystemLogsTask());

      fireEvent.click(screen.getByRole('button', { name: 'System Logs', exact: true }));

      expect(await screen.findByText('Failed to retrieve system logs.')).toBeVisible();
      expect(screen.queryByTestId(TEST_LOG_VIEW_ID)).not.toBeInTheDocument();
      fireEvent.click(screen.getByRole('button', { name: 'Details', exact: true }));
      const dialog = await screen.findByRole('dialog');
      expect(
        within(dialog).getByText('Error response: storage temporarily unavailable'),
      ).toBeVisible();
      fireEvent.click(within(dialog).getByRole('button', { name: 'Dismiss' }));
      fireEvent.click(await screen.findByRole('button', { name: 'Refresh' }));

      expect(await screen.findByText('recovered system logs')).toBeVisible();
      expect(screen.queryByText('Failed to retrieve system logs.')).not.toBeInTheDocument();
      expect(readFileSpy).toHaveBeenCalledTimes(2);
      expect(consoleErrorSpy).not.toHaveBeenCalled();
    });

    it('refetches transient artifact errors while running and stops polling when the tab closes', async () => {
      vi.useFakeTimers();
      const readFileSpy = vi
        .spyOn(Apis, 'readFile')
        .mockRejectedValueOnce(new Error('artifact upload in progress'))
        .mockResolvedValue('live system logs');
      renderTask(createSystemLogsTask(driverLogUri, { state: PipelineTaskTaskState.RUNNING }));

      await act(async () => vi.advanceTimersByTimeAsync(20_000));
      expect(readFileSpy).not.toHaveBeenCalled();
      fireEvent.click(screen.getByRole('button', { name: 'System Logs', exact: true }));
      await act(async () => vi.advanceTimersByTimeAsync(1));
      expect(screen.getByText('Failed to retrieve system logs.')).toBeVisible();

      await act(async () => vi.advanceTimersByTimeAsync(12_000));
      // Flush AutoSizer's animation frame after the recovered log viewer mounts.
      await act(async () => vi.advanceTimersByTimeAsync(20));
      expect(screen.getByText('live system logs')).toBeVisible();
      expect(screen.queryByText('Failed to retrieve system logs.')).not.toBeInTheDocument();
      expect(readFileSpy).toHaveBeenCalledTimes(2);

      fireEvent.click(screen.getByRole('button', { name: 'Task Details', exact: true }));
      await act(async () => vi.advanceTimersByTimeAsync(20_000));
      expect(readFileSpy).toHaveBeenCalledTimes(2);
    });

    it.each(['task', 'URI', 'namespace'])(
      'does not retain stale system logs when the %s changes',
      async (changedSource) => {
        let resolveNextLogs!: (logs: string) => void;
        const nextLogs = new Promise<string>((resolve) => {
          resolveNextLogs = resolve;
        });
        const readFileSpy = vi
          .spyOn(Apis, 'readFile')
          .mockResolvedValueOnce('previous system logs')
          .mockReturnValueOnce(nextLogs);
        const view = renderTask(createSystemLogsTask());
        fireEvent.click(screen.getByRole('button', { name: 'System Logs', exact: true }));
        expect(await screen.findByText('previous system logs')).toBeVisible();

        view.rerender(
          taskView(
            createSystemLogsTask(
              changedSource === 'URI' ? 's3://pipeline-root/retry-driver-logs.txt' : driverLogUri,
              changedSource === 'task' ? { task_id: 'second-task-id' } : {},
            ),
            { namespace: changedSource === 'namespace' ? 'second-namespace' : TEST_NAMESPACE },
          ),
        );

        await waitFor(() => expect(readFileSpy).toHaveBeenCalledTimes(2));
        expect(screen.queryByText('previous system logs')).not.toBeInTheDocument();
        expect(screen.queryByTestId(TEST_LOG_VIEW_ID)).not.toBeInTheDocument();
        await act(async () => resolveNextLogs('current system logs'));
        expect(await screen.findByText('current system logs')).toBeVisible();
      },
    );

    it('ignores a late artifact response from a previously selected task', async () => {
      let resolvePreviousLogs!: (logs: string) => void;
      const previousLogs = new Promise<string>((resolve) => {
        resolvePreviousLogs = resolve;
      });
      const readFileSpy = vi
        .spyOn(Apis, 'readFile')
        .mockReturnValueOnce(previousLogs)
        .mockResolvedValueOnce('current task system logs');
      const view = renderTask(createSystemLogsTask());
      fireEvent.click(screen.getByRole('button', { name: 'System Logs', exact: true }));
      await waitFor(() => expect(readFileSpy).toHaveBeenCalledTimes(1));

      view.rerender(taskView(createSystemLogsTask(driverLogUri, { task_id: 'second-task-id' })));
      expect(await screen.findByText('current task system logs')).toBeVisible();
      await act(async () => resolvePreviousLogs('previous task system logs'));

      expect(screen.getByText('current task system logs')).toBeVisible();
      expect(screen.queryByText('previous task system logs')).not.toBeInTheDocument();
    });

    it('retrieves a newly available URI on task refresh without resetting the selected tab', async () => {
      const readFileSpy = vi.spyOn(Apis, 'readFile').mockResolvedValue('new system logs');
      const view = renderTask(createTask());
      fireEvent.click(screen.getByRole('button', { name: 'System Logs', exact: true }));
      expect(await screen.findByText('System logs are not available yet.')).toBeVisible();
      expect(readFileSpy).not.toHaveBeenCalled();

      view.rerender(taskView(createSystemLogsTask()));

      expect(await screen.findByText('new system logs')).toBeVisible();
      expect(screen.queryByText('System logs are not available yet.')).not.toBeInTheDocument();
      expect(readFileSpy).toHaveBeenCalledTimes(1);
    });

    const deniedRefreshes = [
      ['Logs', 401],
      ['Logs', 403],
      ['System Logs', 401],
      ['System Logs', 403],
    ] as const;

    it.each(deniedRefreshes)('clears retained %s on a %i refresh', async (tab, status) => {
      const task = createSystemLogsTask(driverLogUri, { state: PipelineTaskTaskState.RUNNING });
      const view = renderTask(task);
      vi.spyOn(window, 'fetch')
        .mockResolvedValueOnce(new Response('live output'))
        .mockResolvedValueOnce(new Response('access denied', { status }));
      fireEvent.click(screen.getByText(tab));
      expect(await screen.findByText('live output')).toBeVisible();
      view.rerender(taskView({ ...task, state: PipelineTaskTaskState.SUCCEEDED }));
      expect(await screen.findByText(/Failed to retrieve (pod|system) logs/)).toBeVisible();
      expect(screen.queryByText('live output')).toBeNull();
    });

    it.each(deniedRefreshes)(
      'clears retained %s when the deadline interrupts a %i body',
      async (tab, status) => {
        vi.useFakeTimers();
        const task = createSystemLogsTask(driverLogUri, { state: PipelineTaskTaskState.RUNNING });
        const view = renderTask(task);
        vi.spyOn(window, 'fetch')
          .mockResolvedValueOnce(new Response('live output'))
          .mockImplementationOnce(async (_url, init) => {
            const body = new ReadableStream({
              start(controller) {
                init?.signal?.addEventListener('abort', () =>
                  controller.error(init.signal?.reason),
                );
              },
            });
            return new Response(body, { status });
          });

        fireEvent.click(screen.getByText(tab));
        await act(async () => vi.advanceTimersByTimeAsync(120));
        expect(screen.getByText('live output')).toBeVisible();

        view.rerender(taskView({ ...task, state: PipelineTaskTaskState.SUCCEEDED }));
        await act(async () => vi.advanceTimersByTimeAsync(120_100));
        expect(screen.queryByText('live output')).toBeNull();
        expect(screen.getByText(/Failed to retrieve (pod|system) logs/)).toBeVisible();
      },
    );

    it.each(['Logs', 'System Logs'])(
      'gives terminal %s 120 seconds and retains the live output on timeout',
      async (tab) => {
        vi.useFakeTimers();
        const task = createSystemLogsTask(driverLogUri, { state: PipelineTaskTaskState.RUNNING });
        const view = renderTask(task);
        const fetch = vi
          .spyOn(window, 'fetch')
          .mockResolvedValueOnce(new Response('live output'))
          .mockImplementationOnce(
            (_url, init) =>
              new Promise((_resolve, reject) => {
                init?.signal?.addEventListener('abort', () => reject(init.signal?.reason));
              }),
          )
          .mockResolvedValueOnce(new Response('final output'));
        fireEvent.click(screen.getByText(tab));
        await act(async () => vi.advanceTimersByTimeAsync(120));
        expect(screen.getByText('live output')).toBeVisible();

        view.rerender(taskView({ ...task, state: PipelineTaskTaskState.SUCCEEDED }));
        await act(async () => vi.advanceTimersByTimeAsync(119_000));
        expect(fetch.mock.calls[1][1]?.signal?.aborted).toBe(false);
        expect(screen.getByText('live output')).toBeVisible();
        await act(async () => vi.advanceTimersByTimeAsync(1_100));
        expect(fetch.mock.calls[1][1]?.signal?.aborted).toBe(true);
        expect(screen.getByText('live output')).toBeVisible();
        expect(screen.getByText(/Showing the last successful read/)).toBeVisible();
        fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
        await act(async () => vi.advanceTimersByTimeAsync(120));
        expect(screen.getByText('final output')).toBeVisible();
        expect(screen.queryByText(/Showing the last successful read/)).toBeNull();
      },
    );

    it('preserves the driver initialization warning after a failed terminal read', async () => {
      const task = createTask({
        state: PipelineTaskTaskState.RUNNING,
        pods: [{ name: 'driver-pod', type: PipelineTaskTaskPodType.DRIVER }],
      });
      vi.spyOn(Apis, 'getPodLogs')
        .mockResolvedValueOnce('driver output')
        .mockRejectedValueOnce(new Error('unavailable'));
      const view = renderTask(task);
      fireEvent.click(screen.getByText('Logs'));
      expect(await screen.findByText('driver output')).toBeVisible();
      view.rerender(taskView({ ...task, state: PipelineTaskTaskState.FAILED }));
      expect(
        await screen.findByText(
          /Could not refresh logs.*driver initialization logs.*not component executor output/,
        ),
      ).toBeVisible();
      expect(screen.getByText('driver output')).toBeVisible();
    });

    it.each(['Logs', 'System Logs'])(
      'does not retain %s after a different source fails',
      async (tab) => {
        const task = createSystemLogsTask();
        const view = renderTask(task);
        vi.spyOn(window, 'fetch')
          .mockResolvedValueOnce(new Response('previous output'))
          .mockRejectedValueOnce(new Error('unavailable'));
        fireEvent.click(screen.getByText(tab));
        expect(await screen.findByText('previous output')).toBeVisible();
        view.rerender(
          taskView(
            createSystemLogsTask('s3://pipeline-root/retry.txt', {
              pods: [{ name: 'retry', type: PipelineTaskTaskPodType.EXECUTOR }],
            }),
          ),
        );
        expect(await screen.findByText(/Failed to retrieve (pod|system) logs/)).toBeVisible();
        expect(screen.queryByText('previous output')).toBeNull();
      },
    );

    it('keeps a throttle when the deadline interrupts its response body', async () => {
      const controller = new AbortController();
      const throttle = new RateLimitError('busy', '60');
      vi.spyOn(Apis, 'readFile').mockImplementationOnce(async () => {
        controller.abort();
        throw throttle;
      });
      await expect(getDriverLogsInfo(driverLogUri, TEST_NAMESPACE, controller.signal)).rejects.toBe(
        throttle,
      );
    });

    it.each(['Logs', 'System Logs'])('keeps %s visible after a refresh timeout', async (tab) => {
      vi.useFakeTimers();
      renderTask(createSystemLogsTask(driverLogUri, { state: PipelineTaskTaskState.RUNNING }));
      vi.spyOn(window, 'fetch')
        .mockResolvedValueOnce(new Response('last complete output'))
        .mockImplementation(
          (_url, init) =>
            new Promise((_resolve, reject) => {
              init?.signal?.addEventListener('abort', () => reject(init.signal?.reason));
            }),
        );
      fireEvent.click(screen.getByText(tab));
      await act(async () => vi.advanceTimersByTimeAsync(120));
      expect(screen.getByText('last complete output')).toBeVisible();
      await act(async () => vi.advanceTimersByTimeAsync(42_000));
      expect(screen.getByText('last complete output')).toBeVisible();
      expect(screen.getByText(/Showing the last successful read/)).toBeVisible();
    });

    it.each(['Logs', 'System Logs'])(
      'keeps the last complete %s visible through throttled refreshes',
      async (tab) => {
        vi.useFakeTimers();
        renderTask(
          createSystemLogsTask(driverLogUri, {
            state: PipelineTaskTaskState.RUNNING,
          }),
        );
        const read = tab === 'Logs' ? vi.spyOn(Apis, 'getPodLogs') : vi.spyOn(Apis, 'readFile');
        read
          .mockResolvedValueOnce('last complete output')
          .mockImplementationOnce(async () => {
            throw new RateLimitError('busy', '30');
          })
          .mockResolvedValue('fresh output');
        fireEvent.click(screen.getByText(tab));
        await act(async () => vi.advanceTimersByTimeAsync(100));
        await act(async () => vi.advanceTimersByTimeAsync(20));
        expect(screen.getByText('last complete output')).toBeVisible();
        await act(async () => vi.advanceTimersByTimeAsync(12_000));
        expect(screen.getByText('last complete output')).toBeVisible();
        fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
        await act(async () => vi.advanceTimersByTimeAsync(24_000));
        expect(read).toHaveBeenCalledTimes(2);
        expect(screen.getByText('last complete output')).toBeVisible();
        await act(async () => vi.advanceTimersByTimeAsync(24_000));
        expect(screen.getByText('fresh output')).toBeVisible();
        expect(screen.queryByRole('button', { name: 'Refresh' })).toBeNull();
      },
    );

    it.each(['executor', 'driver'])(
      'isolates a throttled %s artifact from pods and other namespaces',
      async (source) => {
        const task = createSystemLogsTask(driverLogUri, {
          pods: [],
          outputs: {
            artifacts: [
              { artifact_key: 'executor-logs', artifacts: [{ uri: 's3://bucket/logs.txt' }] },
            ],
          },
        });
        const tab = source === 'executor' ? 'Logs' : 'System Logs';
        const view = renderTask(task);
        const read = vi
          .spyOn(Apis, 'readFile')
          .mockRejectedValueOnce(new RateLimitError('busy', '600'))
          .mockResolvedValue('healthy namespace');
        vi.spyOn(Apis, 'getPodLogs').mockResolvedValue('healthy pod');

        fireEvent.click(screen.getByText(tab));
        fireEvent.click(await screen.findByRole('button', { name: 'Refresh' }));
        await screen.findByText(
          source === 'executor'
            ? 'Failed to retrieve pod logs.'
            : 'Failed to retrieve system logs.',
        );
        expect(read).toHaveBeenCalledTimes(1);
        view.rerender(taskView(createTask({ task_id: 'other' })));
        fireEvent.click(screen.getByText('Logs'));
        expect(await screen.findByText('healthy pod')).toBeVisible();
        view.rerender(taskView(task, { namespace: 'other-ns' }));
        fireEvent.click(screen.getByText(tab));
        expect(await screen.findByText('healthy namespace')).toBeVisible();
        expect(read).toHaveBeenCalledTimes(2);
      },
    );

    it('fetches final system logs when the parent run finishes and stops polling', async () => {
      vi.useFakeTimers();
      const readFileSpy = vi
        .spyOn(Apis, 'readFile')
        .mockResolvedValueOnce('live system logs')
        .mockResolvedValue('final system logs');
      const task = createSystemLogsTask(driverLogUri, { state: PipelineTaskTaskState.RUNNING });
      const view = renderTask(task, { sourceFinished: false });
      fireEvent.click(screen.getByRole('button', { name: 'System Logs', exact: true }));
      await act(async () => vi.advanceTimersByTimeAsync(1));
      expect(screen.getByText('live system logs')).toBeVisible();

      view.rerender(taskView(task, { sourceFinished: true }));
      await act(async () => vi.advanceTimersByTimeAsync(1));
      expect(screen.getByText('final system logs')).toBeVisible();
      expect(readFileSpy).toHaveBeenCalledTimes(2);
      await act(async () => vi.advanceTimersByTimeAsync(20_000));
      expect(readFileSpy).toHaveBeenCalledTimes(2);
    });
  });

  it('shows an error when pod logs and the native artifact fallback are unavailable', async () => {
    const getPodLogsSpy = vi
      .spyOn(Apis, 'getPodLogs')
      .mockRejectedValue(new Error('Failed to retrieve pod logs'));
    renderTask(createTask());

    fireEvent.click(await screen.findByText('Logs'));

    await waitFor(() => expect(getPodLogsSpy).toHaveBeenCalled());
    await screen.findByText('Failed to retrieve pod logs.');
  });

  it.each(['executor', 'driver', 'artifact'])(
    'cancels a pending %s read when the task panel unmounts',
    async (source) => {
      const fetch = vi.spyOn(window, 'fetch').mockImplementation(
        (_url, init) =>
          new Promise((_resolve, reject) => {
            init?.signal?.addEventListener('abort', () => reject(init.signal?.reason));
          }),
      );
      const task = createTask({
        pods:
          source === 'executor'
            ? [{ name: TEST_POD_NAME, type: PipelineTaskTaskPodType.EXECUTOR }]
            : [{ name: 'driver', type: PipelineTaskTaskPodType.DRIVER }],
        outputs:
          source === 'artifact'
            ? {
                artifacts: [
                  {
                    artifact_key: 'executor-logs',
                    artifacts: [{ uri: 's3://pipeline-root/logs.txt' }],
                  },
                ],
              }
            : undefined,
      });
      const { unmount } = renderTask(task);
      const logs = await screen.findByText('Logs');
      fetch.mockClear();
      fireEvent.click(logs);
      await waitFor(() => expect(fetch).toHaveBeenCalledTimes(1));
      const [url, init] = fetch.mock.calls[0];
      expect(String(url)).toContain(source === 'artifact' ? 'artifacts/get' : 'k8s/pod/logs');
      expect(init?.signal?.aborted).toBe(false);
      unmount();
      expect(init?.signal?.aborted).toBe(true);
      expect(fetch).toHaveBeenCalledTimes(1);
    },
  );

  it('displays pod logs on the execution side panel', async () => {
    const getPodLogsSpy = vi.spyOn(Apis, 'getPodLogs').mockResolvedValue('test-logs-details');
    renderTask(createTask());

    fireEvent.click(await screen.findByText('Logs'));

    await waitFor(() => expect(getPodLogsSpy).toHaveBeenCalled());
    await screen.findByTestId(TEST_LOG_VIEW_ID);
  });

  it('retrieves pod logs without an experiment namespace', async () => {
    const getPodLogsSpy = vi.spyOn(Apis, 'getPodLogs').mockResolvedValue('test-logs-details');

    const logsInfo = await getLogsInfo(createTask(), TEST_RUN_ID);

    expect(logsInfo.get(LOGS_DETAILS)).toBe('test-logs-details');
    expect(getPodLogsSpy).toHaveBeenCalledWith(
      TEST_RUN_ID,
      TEST_POD_NAME,
      '',
      '2026-08-11',
      undefined,
    );
  });

  it('falls back to explicitly labeled driver logs when executor output is unavailable', async () => {
    const getPodLogsSpy = vi.spyOn(Apis, 'getPodLogs').mockResolvedValue('driver diagnostics');

    const logsInfo = await getLogsInfo(
      createTask({ pods: [{ name: 'driver-pod', type: PipelineTaskTaskPodType.DRIVER }] }),
      TEST_RUN_ID,
      TEST_NAMESPACE,
    );

    expect(getPodLogsSpy).toHaveBeenCalledWith(
      TEST_RUN_ID,
      'driver-pod',
      TEST_NAMESPACE,
      '2026-08-11',
      undefined,
    );
    expect(logsInfo.get(LOGS_DETAILS)).toBe('driver diagnostics');
    expect(logsInfo.get(LOGS_BANNER_MESSAGE)).toBe(
      'Showing driver initialization logs. These are not component executor output logs.',
    );
  });

  it('shows the driver-log label alongside driver diagnostics', async () => {
    vi.spyOn(Apis, 'getPodLogs').mockResolvedValue('driver diagnostics');
    renderTask(
      createTask({ pods: [{ name: 'driver-pod', type: PipelineTaskTaskPodType.DRIVER }] }),
    );

    fireEvent.click(await screen.findByText('Logs'));

    await screen.findByText(
      'Showing driver initialization logs. These are not component executor output logs.',
    );
    screen.getByTestId(TEST_LOG_VIEW_ID);
  });

  it('prefers executor pod logs when both executor and driver pods are available', async () => {
    const getPodLogsSpy = vi.spyOn(Apis, 'getPodLogs').mockResolvedValue('executor output');

    const logsInfo = await getLogsInfo(
      createTask({
        pods: [
          { name: 'driver-pod', type: PipelineTaskTaskPodType.DRIVER },
          { name: TEST_POD_NAME, type: PipelineTaskTaskPodType.EXECUTOR },
        ],
      }),
      TEST_RUN_ID,
      TEST_NAMESPACE,
    );

    expect(getPodLogsSpy).toHaveBeenCalledTimes(1);
    expect(getPodLogsSpy).toHaveBeenCalledWith(
      TEST_RUN_ID,
      TEST_POD_NAME,
      TEST_NAMESPACE,
      '2026-08-11',
      undefined,
    );
    expect(logsInfo.get(LOGS_DETAILS)).toBe('executor output');
    expect(logsInfo.has(LOGS_BANNER_MESSAGE)).toBe(false);
  });

  it('uses the latest executor pod appended for a retried task', async () => {
    const getPodLogsSpy = vi.spyOn(Apis, 'getPodLogs').mockResolvedValue('latest output');

    await getLogsInfo(
      createTask({
        pods: [
          { name: 'first-attempt-executor', type: PipelineTaskTaskPodType.EXECUTOR },
          { name: 'retry-executor', type: PipelineTaskTaskPodType.EXECUTOR },
        ],
      }),
      TEST_RUN_ID,
      TEST_NAMESPACE,
    );

    expect(getPodLogsSpy).toHaveBeenCalledWith(
      TEST_RUN_ID,
      'retry-executor',
      TEST_NAMESPACE,
      '2026-08-11',
      undefined,
    );
  });

  it('keeps prior logs visible while a newly discovered source is loading', async () => {
    let resolveRetryLogs: ((logs: string) => void) | undefined;
    const retryLogs = new Promise<string>((resolve) => {
      resolveRetryLogs = resolve;
    });
    const getPodLogsSpy = vi
      .spyOn(Apis, 'getPodLogs')
      .mockResolvedValueOnce('first attempt logs')
      .mockReturnValueOnce(retryLogs);
    const initialTask = createTask({ state: PipelineTaskTaskState.RUNNING });
    const view = renderTask(initialTask);

    fireEvent.click(await screen.findByText('Logs'));
    await waitFor(() => expect(getPodLogsSpy).toHaveBeenCalledTimes(1));
    expect(await screen.findByTestId(TEST_LOG_VIEW_ID)).toBeVisible();

    view.rerender(
      <CommonTestWrapper>
        <RuntimeNodeDetailsV2
          layers={['root']}
          runId={TEST_RUN_ID}
          element={executionElement}
          elementRuntimeInfo={{
            task: createTask({
              state: PipelineTaskTaskState.RUNNING,
              pods: [
                { name: TEST_POD_NAME, type: PipelineTaskTaskPodType.EXECUTOR },
                { name: 'retry-pod', type: PipelineTaskTaskPodType.EXECUTOR },
              ],
            }),
          }}
          namespace={TEST_NAMESPACE}
        />
      </CommonTestWrapper>,
    );

    await waitFor(() => expect(getPodLogsSpy).toHaveBeenCalledTimes(2));
    expect(screen.getByTestId(TEST_LOG_VIEW_ID)).toBeVisible();
    await act(async () => resolveRetryLogs?.('retry logs'));
  });

  it('does not show placeholder logs from a previously selected task', async () => {
    let resolveSecondTaskLogs: ((logs: string) => void) | undefined;
    const secondTaskLogs = new Promise<string>((resolve) => {
      resolveSecondTaskLogs = resolve;
    });
    const getPodLogsSpy = vi
      .spyOn(Apis, 'getPodLogs')
      .mockResolvedValueOnce('first task logs')
      .mockReturnValueOnce(secondTaskLogs);
    const view = renderTask(createTask());

    fireEvent.click(await screen.findByText('Logs'));
    await waitFor(() => expect(getPodLogsSpy).toHaveBeenCalledTimes(1));
    expect(await screen.findByTestId(TEST_LOG_VIEW_ID)).toBeVisible();

    view.rerender(
      <CommonTestWrapper>
        <RuntimeNodeDetailsV2
          layers={['root']}
          runId={TEST_RUN_ID}
          element={{ ...executionElement, id: 'task.train', data: { label: 'train' } }}
          elementRuntimeInfo={{
            task: createTask({
              task_id: 'second-task-id',
              name: 'train',
              pods: [{ name: 'second-pod', type: PipelineTaskTaskPodType.EXECUTOR }],
            }),
          }}
          namespace={TEST_NAMESPACE}
        />
      </CommonTestWrapper>,
    );

    await waitFor(() => expect(getPodLogsSpy).toHaveBeenCalledTimes(2));
    expect(screen.queryByTestId(TEST_LOG_VIEW_ID)).not.toBeInTheDocument();

    await act(async () => resolveSecondTaskLogs?.('second task logs'));
    expect(await screen.findByTestId(TEST_LOG_VIEW_ID)).toBeVisible();
  });

  it('shares an in-flight source within a run and separates different runs', async () => {
    const pending = Promise.withResolvers<string>();
    const read = vi.spyOn(Apis, 'getPodLogs').mockReturnValue(pending.promise);
    const task = createTask();
    render(
      <CommonTestWrapper>
        {[TEST_RUN_ID, TEST_RUN_ID, 'other-run'].map((runId, index) => (
          <RuntimeNodeDetailsV2
            key={index}
            layers={['root']}
            runId={runId}
            element={executionElement}
            elementRuntimeInfo={{ task: { ...task, run_id: runId } }}
            namespace={TEST_NAMESPACE}
          />
        ))}
      </CommonTestWrapper>,
    );
    for (const tab of screen.getAllByText('Logs')) fireEvent.click(tab);
    await waitFor(() => expect(read).toHaveBeenCalledTimes(2));
    expect(read.mock.calls.map(([runId]) => runId)).toEqual([TEST_RUN_ID, 'other-run']);
    await act(async () => pending.resolve('done'));
  });

  it('waits for the next staggered tick after reconnecting and coalesces in-flight reads', async () => {
    vi.useFakeTimers();
    const pending = Promise.withResolvers<string>();
    const read = vi.spyOn(Apis, 'getPodLogs').mockReturnValue(pending.promise);
    renderTask(createTask({ state: PipelineTaskTaskState.RUNNING }));
    try {
      onlineManager.setOnline(false);
      fireEvent.click(screen.getByText('Logs'));
      await act(async () => vi.advanceTimersByTimeAsync(20));
      expect(read).not.toHaveBeenCalled();
      onlineManager.setOnline(true);
      await act(async () => vi.advanceTimersByTimeAsync(1000));
      expect(read).not.toHaveBeenCalled();
      await act(async () => vi.advanceTimersByTimeAsync(12_000));
      expect(read).toHaveBeenCalledTimes(1);
      await act(async () => vi.advanceTimersByTimeAsync(12_000));
      expect(read).toHaveBeenCalledTimes(1);
      pending.resolve('recovered');
      await act(async () => vi.advanceTimersByTimeAsync(20));
      expect(screen.queryByText('Failed to retrieve pod logs.')).toBeNull();
    } finally {
      onlineManager.setOnline(true);
    }
  });

  it('shows cached output during another task’s log cooldown', async () => {
    const view = renderTask(createTask());
    const fetch = vi
      .spyOn(window, 'fetch')
      .mockResolvedValueOnce(
        new Response('busy', { status: 429, headers: { 'Retry-After': '25' } }),
      );
    fireEvent.click(screen.getByText('Logs'));
    await screen.findByText('Failed to retrieve pod logs.');
    view.rerender(
      taskView(createTask({ task_id: 'cached-task', state: PipelineTaskTaskState.CACHED })),
    );
    expect(await screen.findByTestId(TEST_LOG_VIEW_ID)).toBeVisible();
    expect(fetch).toHaveBeenCalledTimes(1);
  });

  it.each(['artifact', 'driver'])(
    'blocks a pending %s fallback during another task’s log cooldown',
    async (source) => {
      const waiting = createTask({
        pods: [
          { name: 'executor', type: PipelineTaskTaskPodType.EXECUTOR },
          { name: 'driver', type: PipelineTaskTaskPodType.DRIVER },
        ],
        outputs:
          source === 'artifact'
            ? {
                artifacts: [
                  { artifact_key: 'executor-logs', artifacts: [{ uri: 's3://bucket/logs.txt' }] },
                ],
              }
            : undefined,
      });
      render(
        <CommonTestWrapper>
          {[waiting, createTask({ task_id: 'busy-task' })].map((task) => (
            <RuntimeNodeDetailsV2
              key={task.task_id}
              layers={['root']}
              runId={TEST_RUN_ID}
              element={executionElement}
              elementRuntimeInfo={{ task }}
              namespace={TEST_NAMESPACE}
            />
          ))}
        </CommonTestWrapper>,
      );
      const pending = Promise.withResolvers<Response>();
      const fetch = vi
        .spyOn(window, 'fetch')
        .mockReturnValueOnce(pending.promise)
        .mockResolvedValueOnce(
          new Response('busy', { status: 429, headers: { 'Retry-After': '25' } }),
        )
        .mockResolvedValueOnce(new Response('unexpected fallback'));
      for (const tab of screen.getAllByText('Logs')) fireEvent.click(tab);
      await screen.findByText('Failed to retrieve pod logs.');
      await act(async () => pending.resolve(unavailableLogSource()));
      expect(fetch).toHaveBeenCalledTimes(2);
      await waitFor(() =>
        expect(screen.getAllByText('Failed to retrieve pod logs.')).toHaveLength(2),
      );
    },
  );

  it('honors Retry-After across manual and automatic refresh and resumes on the same source', async () => {
    vi.useFakeTimers();
    renderTask(createTask({ state: PipelineTaskTaskState.RUNNING }));
    const fetch = vi
      .spyOn(window, 'fetch')
      .mockResolvedValueOnce(
        new Response('busy', { status: 429, headers: { 'Retry-After': '25' } }),
      )
      .mockResolvedValueOnce(new Response('recovered'));
    fireEvent.click(screen.getByText('Logs'));
    await act(async () => vi.advanceTimersByTimeAsync(20));
    expect(screen.getByText('Failed to retrieve pod logs.')).toBeVisible();
    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    await act(async () => vi.advanceTimersByTimeAsync(25_000));
    expect(fetch).toHaveBeenCalledTimes(1);
    await act(async () => vi.advanceTimersByTimeAsync(12_000));
    expect(fetch).toHaveBeenCalledTimes(2);
    expect(fetch.mock.calls[1][0]).toBe(fetch.mock.calls[0][0]);
    expect(screen.queryByText('Failed to retrieve pod logs.')).toBeNull();
  });

  it('discards an interrupted snapshot and recovers from the same pod on the next poll', async () => {
    vi.useFakeTimers();
    renderTask(createTask({ state: PipelineTaskTaskState.RUNNING }));
    const body = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(new TextEncoder().encode('partial output'));
      },
      pull(controller) {
        controller.error(new TypeError('connection reset'));
      },
    });
    const fetch = vi
      .spyOn(window, 'fetch')
      .mockResolvedValueOnce(new Response(body))
      .mockResolvedValueOnce(new Response('complete output'));
    fireEvent.click(screen.getByText('Logs'));
    await act(async () => vi.advanceTimersByTimeAsync(20));
    expect(screen.getByText('Failed to retrieve pod logs.')).toBeVisible();
    expect(screen.queryByTestId(TEST_LOG_VIEW_ID)).toBeNull();
    expect(fetch).toHaveBeenCalledTimes(1);
    await act(async () => vi.advanceTimersByTimeAsync(12_000));
    expect(fetch).toHaveBeenCalledTimes(2);
    expect(fetch.mock.calls[1][0]).toBe(fetch.mock.calls[0][0]);
    expect(screen.queryByText('Failed to retrieve pod logs.')).toBeNull();
    expect(screen.getByTestId(TEST_LOG_VIEW_ID)).toBeVisible();
  });

  describe('on a server that streams the logs of tasks', () => {
    const running = () => createTask({ state: PipelineTaskTaskState.RUNNING, pods: [] });
    const view = (task: V2PipelineTask, supported = true) => (
      <BuildInfoContext.Provider value={{ capabilities: { live_task_logs: { supported } } }}>
        {taskView(task)}
      </BuildInfoContext.Provider>
    );
    // Returns a response whose body the test writes to.
    function openStream() {
      let controller!: ReadableStreamDefaultController<Uint8Array>;
      const body = new ReadableStream<Uint8Array>({ start: (c) => void (controller = c) });
      return {
        response: new Response(body),
        write: (text: string) => controller.enqueue(new TextEncoder().encode(text)),
        end: () => controller.close(),
      };
    }
    const advance = (ms: number) => act(async () => vi.advanceTimersByTimeAsync(ms));

    beforeEach(() => vi.useFakeTimers());

    it('shows output while the task runs, and its saved log afterwards', async () => {
      const stream = openStream();
      const fetch = vi
        .spyOn(window, 'fetch')
        .mockResolvedValueOnce(unavailableLogSource())
        .mockResolvedValueOnce(stream.response);
      const { rerender } = render(view(running()));
      fireEvent.click(screen.getByText('Logs'));
      await advance(0);
      expect(screen.getByText('Waiting for the task to write to its log.')).toBeVisible();

      // It was not launched yet, so the log is asked for again.
      await advance(LIVE_LOG_RECONNECT_MS);
      expect(fetch.mock.calls[1][0]).toBe(
        `apis/v2/runs/${TEST_RUN_ID}/nodes/${TEST_TASK_ID}/log?follow=true`,
      );
      stream.write('epoch 1\n');
      await advance(LIVE_LOG_RENDER_MS);
      expect(screen.queryByText('Waiting for the task to write to its log.')).toBeNull();
      expect(screen.getByTestId(TEST_LOG_VIEW_ID)).toBeVisible();

      let saved!: (text: string) => void;
      const readFile = vi
        .spyOn(Apis, 'readFile')
        .mockImplementation(() => new Promise((resolve) => (saved = resolve)));
      rerender(
        view(
          createTask({
            pods: [],
            outputs: {
              artifacts: [
                {
                  artifact_key: 'executor-logs',
                  artifacts: [{ artifact_id: 'log', uri: 's3://bucket/log' }],
                },
              ],
            },
          }),
        ),
      );
      await advance(20);
      expect(readFile).toHaveBeenCalledTimes(1);
      expect(fetch.mock.calls[1][1]?.signal?.aborted).toBe(true);
      expect(screen.getByTestId(TEST_LOG_VIEW_ID)).toBeVisible();
      saved('epoch 1\ndone');
      await advance(20);
      expect(screen.getByTestId(TEST_LOG_VIEW_ID)).toBeVisible();
      expect(fetch).toHaveBeenCalledTimes(2);
    });

    it('stops following when leaving the Logs tab', async () => {
      const fetch = vi.spyOn(window, 'fetch').mockResolvedValue(openStream().response);
      render(view(running()));
      fireEvent.click(screen.getByText('Logs'));
      await advance(0);
      fireEvent.click(screen.getByText('Task Details'));
      expect(fetch.mock.calls[0][1]?.signal?.aborted).toBe(true);
      await advance(20_000);
      expect(fetch).toHaveBeenCalledTimes(1);
    });

    it('asks for no stream where logs are read by pod', async () => {
      const fetch = vi.spyOn(window, 'fetch');
      render(view(running(), false));
      fireEvent.click(screen.getByText('Logs'));
      await advance(20);
      expect(fetch).not.toHaveBeenCalled();
      expect(screen.getByText('Failed to retrieve pod logs.')).toBeVisible();
    });
  });

  it('cancels a pending read when leaving the Logs tab', async () => {
    renderTask(createTask());
    const read = vi.spyOn(Apis, 'getPodLogs').mockImplementation(() => new Promise(() => {}));
    fireEvent.click(screen.getByText('Logs'));
    await waitFor(() => expect(read).toHaveBeenCalledTimes(1));
    fireEvent.click(screen.getByText('Task Details'));
    expect(read.mock.calls[0][4]?.aborted).toBe(true);
  });

  it('stops log polling when the parent run is terminal', async () => {
    vi.useFakeTimers();
    const getPodLogsSpy = vi.spyOn(Apis, 'getPodLogs').mockResolvedValue('final output');
    renderTask(createTask({ state: PipelineTaskTaskState.RUNNING }), { sourceFinished: true });

    fireEvent.click(screen.getByText('Logs'));
    await act(async () => vi.advanceTimersByTimeAsync(0));
    expect(getPodLogsSpy).toHaveBeenCalledTimes(1);

    await act(async () => vi.advanceTimersByTimeAsync(20_000));
    expect(getPodLogsSpy).toHaveBeenCalledTimes(1);
    vi.useRealTimers();
  });

  it('does not start a driver read when cancellation races a missing executor', async () => {
    const controller = new AbortController();
    const fetch = vi.spyOn(window, 'fetch').mockImplementationOnce(async () => {
      controller.abort();
      return unavailableLogSource();
    });
    const task = createTask({
      pods: [
        { name: TEST_POD_NAME, type: PipelineTaskTaskPodType.EXECUTOR },
        { name: 'driver', type: PipelineTaskTaskPodType.DRIVER },
      ],
    });

    await expect(getLogsInfo(task, TEST_RUN_ID, TEST_NAMESPACE, controller.signal)).rejects.toBe(
      controller.signal.reason,
    );
    expect(fetch).toHaveBeenCalledTimes(1);
  });

  function unavailableLogSource() {
    return new Response('pod was garbage collected', {
      status: 404,
      headers: { 'X-KFP-Log-Source': 'unavailable' },
    });
  }

  it.each([
    ['401', new Response('authentication required', { status: 401 })],
    ['403', new Response('forbidden', { status: 403 })],
    ['unmarked 404', new Response('not found', { status: 404 })],
    ['provider error', new Response('unavailable', { status: 500 })],
    ['cancellation', new DOMException('cancelled', 'AbortError')],
  ] as const)('stops log fallback after %s', async (_, result) => {
    const fetch = vi.spyOn(window, 'fetch');
    if (result instanceof Response) {
      fetch.mockResolvedValue(result);
    } else {
      fetch.mockRejectedValue(result);
    }
    const readFile = vi.spyOn(Apis, 'readFile').mockResolvedValue('artifact content');
    const task = createTask({
      pods: [
        { name: TEST_POD_NAME, type: PipelineTaskTaskPodType.EXECUTOR },
        { name: 'driver', type: PipelineTaskTaskPodType.DRIVER },
      ],
      outputs: {
        artifacts: [
          { artifact_key: 'executor-logs', artifacts: [{ uri: 's3://pipeline-root/logs.txt' }] },
        ],
      },
    });

    const resultInfo = await getLogsInfo(task, TEST_RUN_ID, TEST_NAMESPACE);
    expect(readFile).not.toHaveBeenCalled();
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(resultInfo.has(LOGS_DETAILS)).toBe(false);
  });

  it('does not request driver logs after an interrupted executor response', async () => {
    const response = new Response('partial executor output');
    vi.spyOn(response, 'text').mockRejectedValue(new TypeError('connection reset'));
    const fetch = vi.spyOn(window, 'fetch').mockResolvedValue(response);
    const task = createTask({
      pods: [
        { name: TEST_POD_NAME, type: PipelineTaskTaskPodType.EXECUTOR },
        { name: 'driver', type: PipelineTaskTaskPodType.DRIVER },
      ],
    });

    const logs = await getLogsInfo(task, TEST_RUN_ID, TEST_NAMESPACE);
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(logs.has(LOGS_DETAILS)).toBe(false);
  });

  it('falls back to the native executor-logs artifact on explicit source unavailability', async () => {
    vi.spyOn(window, 'fetch').mockResolvedValue(unavailableLogSource());
    const readFileSpy = vi.spyOn(Apis, 'readFile').mockResolvedValue('artifact-log-details');
    renderTask(
      createTask({
        outputs: {
          artifacts: [
            {
              artifact_key: 'executor-logs',
              artifacts: [
                {
                  artifact_id: 'logs-artifact',
                  name: 'executor-logs',
                  type: ArtifactArtifactType.Artifact,
                  uri: 's3://pipeline-root/logs.txt',
                  namespace: TEST_NAMESPACE,
                },
              ],
            },
          ],
        },
      }),
    );

    fireEvent.click(await screen.findByText('Logs'));

    await waitFor(() => expect(readFileSpy).toHaveBeenCalled());
    expect(await screen.findByTestId(TEST_LOG_VIEW_ID)).toBeVisible();
  });

  it('reports both pod and executor-artifact errors when both log sources fail', async () => {
    const fetch = vi.spyOn(window, 'fetch').mockResolvedValue(unavailableLogSource());
    vi.spyOn(Apis, 'readFile').mockRejectedValue(new Error('storage credentials expired'));
    const logsInfo = await getLogsInfo(
      createTask({
        pods: [
          { name: TEST_POD_NAME, type: PipelineTaskTaskPodType.EXECUTOR },
          { name: 'driver', type: PipelineTaskTaskPodType.DRIVER },
        ],
        outputs: {
          artifacts: [
            {
              artifact_key: 'executor-logs',
              artifacts: [
                {
                  name: 'executor-logs',
                  uri: 's3://pipeline-root/logs.txt',
                  metadata: { store_session_info: 'stale-session' } as any,
                },
              ],
            },
          ],
        },
      }),
      TEST_RUN_ID,
      TEST_NAMESPACE,
    );

    expect(fetch).toHaveBeenCalledTimes(1);
    expect(logsInfo.get(LOGS_BANNER_MESSAGE)).toBe(
      'Task logs could not be loaded from the saved artifact.',
    );
    expect(logsInfo.get(LOGS_BANNER_ADDITIONAL_INFO)).toContain(
      'Pod logs error: pod was garbage collected',
    );
    expect(logsInfo.get(LOGS_BANNER_ADDITIONAL_INFO)).toContain(
      'Executor logs artifact error: storage credentials expired',
    );
    expect(Apis.readFile).toHaveBeenCalledWith({
      path: {
        bucket: 'pipeline-root',
        key: 'logs.txt',
        keyEncoding: 'storage',
        source: 's3',
      },
      namespace: TEST_NAMESPACE,
    });
  });

  it('explains a failed executor log artifact and retries it on Refresh', async () => {
    vi.spyOn(window, 'fetch').mockImplementation(async () => unavailableLogSource());
    const readFileSpy = vi
      .spyOn(Apis, 'readFile')
      .mockRejectedValue(new Error('storage temporarily unavailable'));
    renderTask(
      createTask({
        outputs: {
          artifacts: [
            {
              artifact_key: 'executor-logs',
              artifacts: [{ uri: 's3://pipeline-root/logs.txt' }],
            },
          ],
        },
      }),
    );

    fireEvent.click(await screen.findByText('Logs'));
    expect(
      await screen.findByText('Task logs could not be loaded from the saved artifact.'),
    ).toBeVisible();
    expect(screen.queryByTestId(TEST_LOG_VIEW_ID)).not.toBeInTheDocument();

    const initialReads = readFileSpy.mock.calls.length;
    readFileSpy.mockResolvedValue('recovered executor logs');
    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    expect(await screen.findByTestId(TEST_LOG_VIEW_ID)).toBeVisible();
    expect(
      screen.queryByText('Task logs could not be loaded from the saved artifact.'),
    ).not.toBeInTheDocument();
    expect(readFileSpy).toHaveBeenCalledTimes(initialReads + 1);
  });

  it('falls back to the current date when the task creation timestamp is invalid', async () => {
    vi.useFakeTimers();
    try {
      vi.setSystemTime(new Date('2026-08-22T12:00:00Z'));
      const getPodLogsSpy = vi.spyOn(Apis, 'getPodLogs').mockResolvedValue('executor logs');

      const logsInfo = await getLogsInfo(
        createTask({
          create_time: new Date('invalid'),
          pods: [{ name: 'executor-pod', type: PipelineTaskTaskPodType.EXECUTOR }],
        }),
        TEST_RUN_ID,
        TEST_NAMESPACE,
      );

      expect(logsInfo.get(LOGS_DETAILS)).toBe('executor logs');
      expect(getPodLogsSpy).toHaveBeenCalledWith(
        TEST_RUN_ID,
        'executor-pod',
        TEST_NAMESPACE,
        '2026-08-22',
        undefined,
      );
    } finally {
      vi.useRealTimers();
    }
  });

  it('returns cached text without retrieving pod logs', async () => {
    const getPodLogsSpy = vi.spyOn(Apis, 'getPodLogs').mockResolvedValue('unused');
    const logsInfo = await getLogsInfo(
      createTask({ state: PipelineTaskTaskState.CACHED }),
      TEST_RUN_ID,
      TEST_NAMESPACE,
    );

    expect(logsInfo.get(LOGS_DETAILS)).toBe('This step output is taken from cache.');
    expect(getPodLogsSpy).not.toHaveBeenCalled();
  });

  it('shows a warning banner with the raw lifecycle message behind Details', () => {
    renderTask(
      createTask({
        state: PipelineTaskTaskState.RUNNING,
        lifecycle_message: 'Back-off pulling image "ghcr.io/example/does-not-exist:v1"',
      }),
    );

    expect(screen.getByText(LIFECYCLE_WARNING_MESSAGE)).toBeInTheDocument();
    expect(
      screen.queryByText('Back-off pulling image "ghcr.io/example/does-not-exist:v1"'),
    ).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Details' }));
    expect(
      screen.getByText('Back-off pulling image "ghcr.io/example/does-not-exist:v1"'),
    ).toBeInTheDocument();
  });

  it('does not say the task may recover once the run has finished', () => {
    renderTask(
      createTask({
        state: PipelineTaskTaskState.RUNNING,
        lifecycle_message: 'OOMKilled (exit code 137)',
      }),
      { sourceFinished: true },
    );

    expect(screen.getByText(LIFECYCLE_ENDED_MESSAGE)).toBeInTheDocument();
    expect(screen.queryByText(LIFECYCLE_WARNING_MESSAGE)).not.toBeInTheDocument();
  });

  it('shows an unclassified lifecycle message as information, not a problem', () => {
    renderTask(
      createTask({
        state: PipelineTaskTaskState.RUNNING,
        lifecycle_message: 'ContainerCreating-ish',
        lifecycle_category: 'unknown',
      }),
    );

    expect(screen.getByText(LIFECYCLE_STATUS_MESSAGE)).toBeInTheDocument();
    expect(screen.queryByText(LIFECYCLE_WARNING_MESSAGE)).not.toBeInTheDocument();
  });

  it('does not say an unclassified status may recover once the run has finished', () => {
    renderTask(
      createTask({
        state: PipelineTaskTaskState.RUNNING,
        lifecycle_message: 'ContainerCreating-ish',
        lifecycle_category: 'unknown',
      }),
      { sourceFinished: true },
    );

    expect(screen.getByText(LIFECYCLE_STATUS_ENDED_MESSAGE)).toBeInTheDocument();
    expect(screen.queryByText(LIFECYCLE_STATUS_MESSAGE)).not.toBeInTheDocument();
  });

  it('keeps the warning wording for a classified lifecycle message', () => {
    renderTask(
      createTask({
        state: PipelineTaskTaskState.RUNNING,
        lifecycle_message: 'Insufficient cpu',
        lifecycle_category: 'scheduling',
      }),
    );

    expect(screen.getByText(LIFECYCLE_WARNING_MESSAGE)).toBeInTheDocument();
    expect(screen.queryByText(LIFECYCLE_STATUS_MESSAGE)).not.toBeInTheDocument();
  });

  it('shows the failure wording, not the information wording, once an unclassified task fails', () => {
    renderTask(
      createTask({
        state: PipelineTaskTaskState.FAILED,
        lifecycle_message: 'ContainerCreating-ish',
        lifecycle_category: 'unknown',
      }),
    );

    expect(screen.getByText(LIFECYCLE_FAILURE_MESSAGE)).toBeInTheDocument();
    expect(screen.queryByText(LIFECYCLE_STATUS_MESSAGE)).not.toBeInTheDocument();
  });

  it('says the task failed, not that it has not failed yet, once a task with a lifecycle message fails', () => {
    renderTask(
      createTask({
        state: PipelineTaskTaskState.FAILED,
        lifecycle_message: 'OOMKilled (exit code 137)',
      }),
    );

    expect(screen.getByText(LIFECYCLE_FAILURE_MESSAGE)).toBeInTheDocument();
    expect(screen.queryByText(LIFECYCLE_WARNING_MESSAGE)).not.toBeInTheDocument();
  });

  it('shows the lifecycle warning banner on a sub-DAG node', () => {
    render(
      <CommonTestWrapper>
        <RuntimeNodeDetailsV2
          layers={['root']}
          runId={TEST_RUN_ID}
          element={{ ...executionElement, type: 'SUB_DAG' } as any}
          elementRuntimeInfo={{
            task: createTask({
              type: PipelineTaskTaskType.DAG,
              state: PipelineTaskTaskState.RUNNING,
              lifecycle_message: 'OOMKilled',
            }),
          }}
          namespace={TEST_NAMESPACE}
        />
      </CommonTestWrapper>,
    );

    expect(screen.getByText(LIFECYCLE_WARNING_MESSAGE)).toBeInTheDocument();
  });

  it('uses the finished-run wording on a sub-DAG node too', () => {
    render(
      <CommonTestWrapper>
        <RuntimeNodeDetailsV2
          layers={['root']}
          runId={TEST_RUN_ID}
          element={{ ...executionElement, type: 'SUB_DAG' } as any}
          elementRuntimeInfo={{
            task: createTask({
              type: PipelineTaskTaskType.DAG,
              state: PipelineTaskTaskState.RUNNING,
              lifecycle_message: 'OOMKilled',
            }),
          }}
          namespace={TEST_NAMESPACE}
          sourceFinished={true}
        />
      </CommonTestWrapper>,
    );

    expect(screen.getByText(LIFECYCLE_ENDED_MESSAGE)).toBeInTheDocument();
    expect(screen.queryByText(LIFECYCLE_WARNING_MESSAGE)).not.toBeInTheDocument();
  });

  it('shows no lifecycle banner when the task has no lifecycle message', () => {
    renderTask(createTask({ state: PipelineTaskTaskState.RUNNING }));
    expect(screen.queryByText(LIFECYCLE_WARNING_MESSAGE)).not.toBeInTheDocument();
  });

  it('shows no lifecycle banner for a task that already succeeded', () => {
    renderTask(
      createTask({
        state: PipelineTaskTaskState.SUCCEEDED,
        lifecycle_message: 'ImagePullBackOff',
      }),
    );
    expect(screen.queryByText(LIFECYCLE_WARNING_MESSAGE)).not.toBeInTheDocument();
  });

  it('displays volume mounts in the task details tab', async () => {
    renderTask(createTask(), {
      pipelineJobString: V2_PVC_TEMPLATE_STRING,
      element: {
        ...executionElement,
        data: { label: 'producer' },
        id: 'task.producer',
      },
    });

    fireEvent.click(await screen.findByText('Task Details'));

    screen.getByText('/data');
    screen.getByText('createpvc');
  });

  it('does not reparse the pipeline job when task polling rerenders the details tab', async () => {
    const convertPipelineSpy = vi.spyOn(WorkflowUtils, 'convertYamlToV2PipelineSpec');
    const convertPlatformSpy = vi.spyOn(WorkflowUtils, 'convertYamlToPlatformSpec');
    const layers = ['root'];
    const producerElement = {
      ...executionElement,
      data: { label: 'producer' },
      id: 'task.producer',
    };
    const view = (task: V2PipelineTask) => (
      <CommonTestWrapper>
        <RuntimeNodeDetailsV2
          element={producerElement}
          elementRuntimeInfo={{ task }}
          layers={layers}
          namespace={TEST_NAMESPACE}
          pipelineJobString={V2_PVC_TEMPLATE_STRING}
          runId={TEST_RUN_ID}
        />
      </CommonTestWrapper>
    );

    const { rerender } = render(view(createTask({ state: PipelineTaskTaskState.RUNNING })));
    fireEvent.click(await screen.findByText('Task Details'));
    const initialPipelineParses = convertPipelineSpy.mock.calls.length;
    const initialPlatformParses = convertPlatformSpy.mock.calls.length;
    expect(initialPipelineParses).toBeGreaterThan(0);
    expect(initialPlatformParses).toBeGreaterThan(0);

    rerender(view(createTask({ state: PipelineTaskTaskState.SUCCEEDED })));
    expect(convertPipelineSpy).toHaveBeenCalledTimes(initialPipelineParses);
    expect(convertPlatformSpy).toHaveBeenCalledTimes(initialPlatformParses);

    convertPipelineSpy.mockRestore();
    convertPlatformSpy.mockRestore();
  });

  it('formats task timestamps consistently with other details pages', () => {
    const createdAt = new Date('2026-08-11T12:00:00Z');
    const finishedAt = new Date('2026-08-11T12:05:00Z');

    expect(
      getTaskDetailsFields(
        executionElement,
        createTask({ create_time: createdAt, end_time: finishedAt }),
      ),
    ).toEqual(
      expect.arrayContaining([
        ['Created At', createdAt.toLocaleString()],
        ['Finished At', finishedAt.toLocaleString()],
      ]),
    );
  });

  it('shows native task identity, scope, pod roles, cache identity, and state history', () => {
    const updatedAt = new Date('2026-08-11T12:01:00Z');
    const fields = getTaskDetailsFields(
      executionElement,
      createTask({
        cache_fingerprint: 'cache-fingerprint',
        parent_task_id: 'parent-task',
        pods: [
          {
            name: 'executor-pod',
            type: PipelineTaskTaskPodType.EXECUTOR,
            uid: 'executor-uid',
          },
        ],
        scope_path: 'root.preprocess',
        state_history: [
          {
            error: { message: 'image pull delayed' },
            state: PipelineTaskTaskState.RUNNING,
            update_time: updatedAt,
          },
        ],
        type_attributes: { iteration_index: '2' },
      }),
    );

    expect(fields).toEqual(
      expect.arrayContaining([
        ['Task type', PipelineTaskTaskType.RUNTIME],
        ['Parent task ID', 'parent-task'],
        ['Scope path', 'root.preprocess'],
        ['Cache fingerprint', 'cache-fingerprint'],
        ['Type attributes', '{"iteration_index":"2"}'],
        ['State history', `Running · ${updatedAt.toLocaleString()} · image pull delayed`],
      ]),
    );
  });

  it('keeps pod identities behind a collapsed section in their recorded order', async () => {
    renderTask(
      createTask({
        pods: [
          { name: 'driver-first', uid: 'driver-uid', type: PipelineTaskTaskPodType.DRIVER },
          { name: 'executor-first', uid: 'first-uid', type: PipelineTaskTaskPodType.EXECUTOR },
          { name: 'executor-retry', uid: 'retry-uid', type: PipelineTaskTaskPodType.EXECUTOR },
        ],
      }),
    );
    fireEvent.click(await screen.findByText('Task Details'));
    const section = screen.getByText('Pods (3)').closest('details');
    expect(section).not.toHaveAttribute('open');
    expect(section).toHaveTextContent('Pod 1 · DRIVER');
    expect(section).toHaveTextContent('driver-first');
    expect(section).toHaveTextContent('Pod 3 · EXECUTOR');
    expect(section).toHaveTextContent('executor-retry');
    expect(section).toHaveTextContent('retry-uid');
    fireEvent.click(screen.getByText('Pods (3)'));
    expect(section).toHaveAttribute('open');
  });

  it('retains a failed retry error in history without displaying it as the successful task message', () => {
    const task = createTask({
      status_metadata: { message: 'failed to execute component: exit status 1' },
      state_history: [
        { state: PipelineTaskTaskState.FAILED, error: { message: 'attempt failed' } },
        { state: PipelineTaskTaskState.SUCCEEDED },
      ],
    });
    const fields = getTaskDetailsFields(executionElement, task);
    expect(fields.some(([name]) => name === 'Message')).toBe(false);
    expect(fields.find(([name]) => name === 'State history')?.[1]).toContain('attempt failed');
    expect(
      getTaskDetailsFields(executionElement, { ...task, state: PipelineTaskTaskState.FAILED }),
    ).toContainEqual(['Message', 'failed to execute component: exit status 1']);
  });

  it('renders each state transition in its own row with a separate timestamp column', async () => {
    const startedAt = new Date('2026-08-11T12:00:00Z');
    const failedAt = new Date('2026-08-11T12:01:00Z');
    const finishedAt = new Date('2026-08-11T12:02:00Z');
    renderTask(
      createTask({
        state_history: [
          { state: PipelineTaskTaskState.RUNNING, update_time: startedAt },
          {
            state: PipelineTaskTaskState.FAILED,
            update_time: failedAt,
            error: { message: 'first attempt failed' },
          },
          { state: PipelineTaskTaskState.SUCCEEDED, update_time: finishedAt },
        ],
      }),
    );
    fireEvent.click(await screen.findByText('Task Details'));

    const history = screen.getByRole('table', { name: 'State history' });
    const rows = within(history).getAllByRole('row');
    expect(rows).toHaveLength(4);
    expect(
      within(rows[1])
        .getAllByRole('cell')
        .map((cell) => cell.textContent),
    ).toEqual(['Running', startedAt.toLocaleString()]);
    expect(within(rows[2]).getAllByRole('cell')[0]).toHaveTextContent('first attempt failed');
    expect(
      within(rows[3])
        .getAllByRole('cell')
        .map((cell) => cell.textContent),
    ).toEqual(['Succeeded', finishedAt.toLocaleString()]);
  });

  it('formats artifact timestamps consistently with other details pages', () => {
    const createdAt = new Date('2026-08-11T12:00:00Z');
    const artifactElement = {
      data: { label: 'model' },
      id: 'artifact.preprocess.model',
      position: { x: 100, y: 100 },
      type: 'ARTIFACT',
    } as const;

    render(
      <CommonTestWrapper>
        <RuntimeNodeDetailsV2
          layers={['root']}
          element={artifactElement}
          elementRuntimeInfo={{
            task: createTask(),
            artifactGroup: {
              artifact_key: 'model',
              artifacts: [{ name: 'model', created_at: createdAt }],
            },
          }}
          namespace={TEST_NAMESPACE}
        />
      </CommonTestWrapper>,
    );

    screen.getByText(createdAt.toLocaleString());
  });

  it('uses the native output key to restore legacy UI metadata visualizations', async () => {
    const loadSpy = vi.spyOn(OutputArtifactLoader, 'loadResult').mockResolvedValue({
      configs: [{ data: [['restored']], labels: ['value'], type: PlotType.TABLE }],
      errors: [],
    });
    const artifactElement = {
      data: { label: 'legacy-output' },
      id: 'artifact.preprocess.mlpipeline-ui-metadata',
      position: { x: 100, y: 100 },
      type: 'ARTIFACT',
    } as const;

    render(
      <CommonTestWrapper>
        <RuntimeNodeDetailsV2
          layers={['root']}
          element={artifactElement}
          elementRuntimeInfo={{
            task: createTask(),
            artifactGroup: {
              artifact_key: 'mlpipeline-ui-metadata',
              artifacts: [
                {
                  artifact_id: 'legacy-metadata-1',
                  name: 'legacy-output',
                  uri: 's3://reports/metadata.json',
                },
              ],
            },
          }}
          namespace={TEST_NAMESPACE}
        />
      </CommonTestWrapper>,
    );

    fireEvent.click(screen.getByText('Visualization'));

    expect(await screen.findByText('restored')).toBeVisible();
    expect(loadSpy).toHaveBeenCalledTimes(1);
  });

  it('lazy-loads a Parquet Dataset preview only in its Visualization tab', async () => {
    const read = vi
      .spyOn(Apis, 'getArtifactContentPreview')
      .mockResolvedValue(JSON.stringify(datasetPreview));
    const rawRead = vi.spyOn(Apis, 'readFile');
    render(
      <CommonTestWrapper>
        <RuntimeNodeDetailsV2
          layers={['root']}
          element={{
            data: { label: 'dataset' },
            id: 'artifact.preprocess.dataset',
            position: { x: 100, y: 100 },
            type: 'ARTIFACT',
          }}
          elementRuntimeInfo={{
            task: createTask(),
            artifactGroup: {
              artifact_key: 'dataset',
              artifacts: [
                {
                  artifact_id: 'dataset-1',
                  type: ArtifactArtifactType.Dataset,
                  uri: 's3://bucket/dataset',
                  metadata: { _kfp_preview: { version: 1, path: '_kfp_preview.json' } },
                },
              ],
            },
          }}
          namespace={TEST_NAMESPACE}
        />
      </CommonTestWrapper>,
    );
    expect(read).not.toHaveBeenCalled();
    fireEvent.click(screen.getByText('Visualization'));
    expect(await screen.findByRole('table', { name: 'Dataset sample' })).toBeVisible();
    expect(screen.queryByText('There is no metrics artifact available in this step.')).toBeNull();
    expect(read.mock.calls.filter(([, , signal]) => !signal?.aborted)).toEqual([
      ['dataset-1', TEST_NAMESPACE, expect.objectContaining({ aborted: false })],
    ]);
    expect(rawRead).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: 'Artifact Info' }));
    expect(screen.queryByRole('table', { name: 'Dataset sample' })).toBeNull();
  });

  it('offers every collected member without fetching a preview before selection', async () => {
    const read = vi
      .spyOn(Apis, 'getArtifactContentPreview')
      .mockResolvedValue(JSON.stringify(datasetPreview));
    const root: V2PipelineTask = {
      task_id: 'root-task',
      name: 'root',
      type: PipelineTaskTaskType.ROOT,
    };
    const task = createTask({
      parent_task_id: root.task_id,
      outputs: {
        artifacts: [1, 2].map((index) => ({
          artifact_key: 'datasets',
          artifacts: [
            {
              artifact_id: `dataset-${index}`,
              name: 'dataset',
              type: ArtifactArtifactType.Dataset,
              uri: `s3://bucket/dataset-${index}`,
              metadata: { _kfp_preview: { version: 1, path: '_kfp_preview.json' } },
            },
          ],
        })),
      },
    });
    const element = {
      data: { label: 'datasets' },
      id: 'artifact.preprocess.datasets',
      position: { x: 100, y: 100 },
      type: 'ARTIFACT',
    } as const;
    render(
      <CommonTestWrapper>
        <RuntimeNodeDetailsV2
          layers={['root']}
          element={element}
          elementRuntimeInfo={getNodeRuntimeInfo(element, [root, task], ['root'])}
          namespace={TEST_NAMESPACE}
        />
      </CommonTestWrapper>,
    );
    expect(screen.getByText('Artifact Count')).toBeVisible();
    fireEvent.click(screen.getByRole('button', { name: 'Visualization' }));
    expect(read).not.toHaveBeenCalled();
    fireEvent.mouseDown(screen.getByRole('combobox', { name: 'Artifact preview' }));
    fireEvent.click(screen.getByRole('option', { name: 'dataset (2)', exact: true }));
    await screen.findByRole('table', { name: 'Dataset sample' });
    expect(read.mock.calls.filter(([, , signal]) => !signal?.aborted)).toEqual([
      ['dataset-2', TEST_NAMESPACE, expect.objectContaining({ aborted: false })],
    ]);
  });

  it('refreshes an artifact visualization when the producing task finishes', async () => {
    const readFileSpy = vi.spyOn(Apis, 'readFile').mockResolvedValue('<h1>Report</h1>');
    const artifactElement = {
      data: { label: 'report' },
      id: 'artifact.preprocess.report',
      position: { x: 100, y: 100 },
      type: 'ARTIFACT',
    } as const;
    const view = (state: PipelineTaskTaskState) => (
      <CommonTestWrapper>
        <RuntimeNodeDetailsV2
          layers={['root']}
          element={artifactElement}
          elementRuntimeInfo={{
            task: createTask({ state }),
            artifactGroup: {
              artifact_key: 'report',
              artifacts: [
                {
                  artifact_id: 'live-report',
                  name: 'report',
                  type: ArtifactArtifactType.HTML,
                  uri: 's3://reports/output.html',
                },
              ],
            },
          }}
          namespace={TEST_NAMESPACE}
        />
      </CommonTestWrapper>
    );

    const { rerender } = render(view(PipelineTaskTaskState.RUNNING));
    fireEvent.click(screen.getByText('Visualization'));
    await waitFor(() => expect(readFileSpy).toHaveBeenCalledTimes(1));

    rerender(view(PipelineTaskTaskState.SUCCEEDED));
    await waitFor(() => expect(readFileSpy).toHaveBeenCalledTimes(2));
  });

  it('finalizes an artifact visualization when the parent run finishes first', async () => {
    const readFileSpy = vi.spyOn(Apis, 'readFile').mockResolvedValue('<h1>Report</h1>');
    const artifactElement = {
      data: { label: 'report' },
      id: 'artifact.preprocess.report',
      position: { x: 100, y: 100 },
      type: 'ARTIFACT',
    } as const;
    const view = (sourceFinished: boolean) => (
      <CommonTestWrapper>
        <RuntimeNodeDetailsV2
          element={artifactElement}
          elementRuntimeInfo={{
            artifactGroup: {
              artifact_key: 'report',
              artifacts: [
                {
                  artifact_id: 'live-report',
                  name: 'report',
                  type: ArtifactArtifactType.HTML,
                  uri: 's3://reports/output.html',
                },
              ],
            },
            task: createTask({ state: PipelineTaskTaskState.RUNNING }),
          }}
          layers={['root']}
          namespace={TEST_NAMESPACE}
          sourceFinished={sourceFinished}
        />
      </CommonTestWrapper>
    );

    const { rerender } = render(view(false));
    fireEvent.click(screen.getByText('Visualization'));
    await waitFor(() => expect(readFileSpy).toHaveBeenCalledTimes(1));

    rerender(view(true));
    await waitFor(() => expect(readFileSpy).toHaveBeenCalledTimes(2));
  });

  describe('debug-pause Resume banner', () => {
    afterEach(() => vi.restoreAllMocks());

    it('does not render a Resume banner for a task with no pause barrier set', () => {
      renderTask(createTask({ state: PipelineTaskTaskState.RUNNING }));
      expect(screen.queryByText('Resume')).not.toBeInTheDocument();
    });

    it('renders a Resume banner describing a "before" barrier', () => {
      renderTask(
        createTask({
          state: PipelineTaskTaskState.RUNNING,
          status_metadata: {
            custom_properties: { debug_pause_barrier: 'before' } as { [key: string]: object },
          },
        }),
      );
      expect(screen.getByText(/paused before running for debugging/)).toBeInTheDocument();
      expect(screen.getByText('Resume')).toBeInTheDocument();
    });

    it('does not render a Resume banner on a finished run with stale pause keys', () => {
      renderTask(
        createTask({
          state: PipelineTaskTaskState.RUNNING,
          status_metadata: {
            custom_properties: { debug_pause_barrier: 'before' } as { [key: string]: object },
          },
        }),
        { sourceFinished: true },
      );
      expect(screen.queryByText(/paused .* for debugging/)).not.toBeInTheDocument();
      expect(screen.queryByText('Resume')).not.toBeInTheDocument();
    });

    it('renders a Resume banner describing an "on_error" barrier', () => {
      renderTask(
        createTask({
          state: PipelineTaskTaskState.RUNNING,
          status_metadata: {
            custom_properties: { debug_pause_barrier: 'on_error' } as { [key: string]: object },
          },
        }),
      );
      expect(screen.getByText(/paused after failing for debugging/)).toBeInTheDocument();
    });

    it('calls UpdateTask via task_2 when Resume is clicked, and disables the button while pending', async () => {
      // Resume refetches the task first, then writes resume_requested into
      // the fresh custom_properties.
      vi.spyOn(Apis.runServiceApiV2, 'task_1').mockResolvedValueOnce(
        createTask({
          state: PipelineTaskTaskState.RUNNING,
          status_metadata: {
            custom_properties: { debug_pause_barrier: 'after' } as { [key: string]: object },
          },
        }),
      );
      const updateSpy = vi.spyOn(Apis.runServiceApiV2, 'task_2').mockResolvedValueOnce({
        task_id: TEST_TASK_ID,
      });

      renderTask(
        createTask({
          state: PipelineTaskTaskState.RUNNING,
          status_metadata: {
            custom_properties: { debug_pause_barrier: 'after' } as { [key: string]: object },
          },
        }),
      );

      const resumeButton = screen.getByText('Resume');
      fireEvent.click(resumeButton);

      await waitFor(() => expect(updateSpy).toHaveBeenCalledTimes(1));
      expect(updateSpy).toHaveBeenCalledWith(
        TEST_RUN_ID,
        TEST_TASK_ID,
        expect.objectContaining({
          task_id: TEST_TASK_ID,
          run_id: TEST_RUN_ID,
          status_metadata: expect.objectContaining({
            custom_properties: expect.objectContaining({
              debug_pause_barrier: 'after',
              debug_pause_resume_requested: 'true',
            }),
          }),
        }),
      );

      fireEvent.click(await screen.findByRole('button', { name: 'Details' }));
      await screen.findByText('Resume requested. The task will continue shortly.');
    });

    it('shows an error message if the resume request fails', async () => {
      vi.spyOn(Apis.runServiceApiV2, 'task_1').mockResolvedValueOnce(
        createTask({
          state: PipelineTaskTaskState.RUNNING,
          status_metadata: {
            custom_properties: { debug_pause_barrier: 'before' } as { [key: string]: object },
          },
        }),
      );
      vi.spyOn(Apis.runServiceApiV2, 'task_2').mockRejectedValueOnce(
        new Error('server unreachable'),
      );

      renderTask(
        createTask({
          state: PipelineTaskTaskState.RUNNING,
          status_metadata: {
            custom_properties: { debug_pause_barrier: 'before' } as { [key: string]: object },
          },
        }),
      );

      fireEvent.click(screen.getByText('Resume'));

      fireEvent.click(await screen.findByRole('button', { name: 'Details' }));
      await screen.findByText(/Failed to request resume: server unreachable/);
    });

    it('re-enables the Resume button when the task parks at a second barrier', async () => {
      vi.spyOn(Apis.runServiceApiV2, 'task_1').mockResolvedValue(
        createTask({
          state: PipelineTaskTaskState.RUNNING,
          status_metadata: {
            custom_properties: { debug_pause_barrier: 'before' } as { [key: string]: object },
          },
        }),
      );
      vi.spyOn(Apis.runServiceApiV2, 'task_2').mockResolvedValue({
        task_id: TEST_TASK_ID,
      });

      const view = (barrier: string | undefined) => (
        <CommonTestWrapper>
          <RuntimeNodeDetailsV2
            layers={['root']}
            onLayerChange={() => {}}
            runId={TEST_RUN_ID}
            element={executionElement}
            elementRuntimeInfo={{
              task: createTask({
                state: PipelineTaskTaskState.RUNNING,
                status_metadata: {
                  custom_properties: (barrier ? { debug_pause_barrier: barrier } : {}) as {
                    [key: string]: object;
                  },
                },
              }),
            }}
            namespace={TEST_NAMESPACE}
          />
        </CommonTestWrapper>
      );

      const { rerender } = render(view('before'));
      fireEvent.click(screen.getByText('Resume'));
      await screen.findByRole('button', { name: 'Details' });
      expect(screen.getByText('Resume')).toBeDisabled();

      // Task resumes, runs, then parks again at the "after" barrier.
      rerender(view(undefined));
      rerender(view('after'));

      expect(screen.getByText(/paused after running for debugging/)).toBeInTheDocument();
      expect(screen.getByText('Resume')).toBeEnabled();
    });

    it('re-enables the Resume button when a different task is selected at the same barrier', async () => {
      vi.spyOn(Apis.runServiceApiV2, 'task_1').mockResolvedValue(
        createTask({
          task_id: 'task-a',
          state: PipelineTaskTaskState.RUNNING,
          status_metadata: {
            custom_properties: { debug_pause_barrier: 'before' } as { [key: string]: object },
          },
        }),
      );
      const updateSpy = vi
        .spyOn(Apis.runServiceApiV2, 'task_2')
        .mockResolvedValue({ task_id: TEST_TASK_ID });

      const view = (taskId: string) => (
        <CommonTestWrapper>
          <RuntimeNodeDetailsV2
            layers={['root']}
            onLayerChange={() => {}}
            runId={TEST_RUN_ID}
            element={executionElement}
            elementRuntimeInfo={{
              task: createTask({
                task_id: taskId,
                state: PipelineTaskTaskState.RUNNING,
                status_metadata: {
                  custom_properties: { debug_pause_barrier: 'before' } as {
                    [key: string]: object;
                  },
                },
              }),
            }}
            namespace={TEST_NAMESPACE}
          />
        </CommonTestWrapper>
      );

      // Task A is resumed at the "before" barrier.
      const { rerender } = render(view('task-a'));
      fireEvent.click(screen.getByText('Resume'));
      await screen.findByRole('button', { name: 'Details' });
      expect(screen.getByText('Resume')).toBeDisabled();

      // Selecting task B, also paused at "before", must not inherit A's
      // successful mutation state - B's Resume was never clicked.
      rerender(view('task-b'));

      expect(screen.getByText(/paused before running for debugging/)).toBeInTheDocument();
      expect(screen.getByText('Resume')).toBeEnabled();
      expect(updateSpy).toHaveBeenCalledTimes(1);
      expect(updateSpy).not.toHaveBeenCalledWith(TEST_RUN_ID, 'task-b', expect.anything());
    });

    it('refuses to resume when the task has moved to a different barrier', async () => {
      // The page's snapshot says "before", but the task has since parked at
      // "after". Writing the stale snapshot back would resurrect the old
      // barrier AND grant resume to the new one nobody approved.
      vi.spyOn(Apis.runServiceApiV2, 'task_1').mockResolvedValueOnce(
        createTask({
          state: PipelineTaskTaskState.RUNNING,
          status_metadata: {
            custom_properties: { debug_pause_barrier: 'after' } as { [key: string]: object },
          },
        }),
      );
      const updateSpy = vi.spyOn(Apis.runServiceApiV2, 'task_2');

      renderTask(
        createTask({
          state: PipelineTaskTaskState.RUNNING,
          status_metadata: {
            custom_properties: { debug_pause_barrier: 'before' } as { [key: string]: object },
          },
        }),
      );

      fireEvent.click(screen.getByText('Resume'));

      fireEvent.click(await screen.findByRole('button', { name: 'Details' }));
      await screen.findByText(/moved from the "before" barrier to "after"/);
      expect(updateSpy).not.toHaveBeenCalled();
    });

    it('refuses to resume when the task is no longer paused', async () => {
      vi.spyOn(Apis.runServiceApiV2, 'task_1').mockResolvedValueOnce(
        createTask({ state: PipelineTaskTaskState.RUNNING }),
      );
      const updateSpy = vi.spyOn(Apis.runServiceApiV2, 'task_2');

      renderTask(
        createTask({
          state: PipelineTaskTaskState.RUNNING,
          status_metadata: {
            custom_properties: { debug_pause_barrier: 'before' } as { [key: string]: object },
          },
        }),
      );

      fireEvent.click(screen.getByText('Resume'));

      fireEvent.click(await screen.findByRole('button', { name: 'Details' }));
      await screen.findByText(/no longer paused/);
      expect(updateSpy).not.toHaveBeenCalled();
    });

    it('merges the resume flag into freshly fetched custom properties', async () => {
      // A property written after the page loaded (e.g. driver_logs_uri) must
      // survive the resume write-back.
      vi.spyOn(Apis.runServiceApiV2, 'task_1').mockResolvedValueOnce(
        createTask({
          state: PipelineTaskTaskState.RUNNING,
          status_metadata: {
            custom_properties: {
              debug_pause_barrier: 'before',
              driver_logs_uri: 's3://pipeline-root/driver-logs.txt',
            } as unknown as { [key: string]: object },
          },
        }),
      );
      const updateSpy = vi
        .spyOn(Apis.runServiceApiV2, 'task_2')
        .mockResolvedValueOnce({ task_id: TEST_TASK_ID });

      renderTask(
        createTask({
          state: PipelineTaskTaskState.RUNNING,
          status_metadata: {
            custom_properties: { debug_pause_barrier: 'before' } as { [key: string]: object },
          },
        }),
      );

      fireEvent.click(screen.getByText('Resume'));

      await waitFor(() => expect(updateSpy).toHaveBeenCalledTimes(1));
      expect(updateSpy).toHaveBeenCalledWith(
        TEST_RUN_ID,
        TEST_TASK_ID,
        expect.objectContaining({
          status_metadata: expect.objectContaining({
            custom_properties: expect.objectContaining({
              debug_pause_barrier: 'before',
              debug_pause_resume_requested: 'true',
              driver_logs_uri: 's3://pipeline-root/driver-logs.txt',
            }),
          }),
        }),
      );
    });
  });
});
