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
  act,
  fireEvent,
  render as rtlRender,
  screen,
  waitFor,
  within,
} from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import type { ReactNode } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter, useLocation, useNavigate } from 'react-router';

import {
  ArtifactArtifactType,
  PipelineTaskTaskState,
  PipelineTaskTaskPodType,
  PipelineTaskTaskType,
  V2PipelineTask,
  V2Run,
  V2RuntimeState,
} from 'src/apisv2/run';
import { V2Experiment, V2ExperimentStorageState } from 'src/apisv2/experiment';
import { RoutePage, RouteParams } from 'src/components/Router';
import { PipelineSpec } from 'src/generated/pipeline_spec';
import { Apis } from 'src/lib/Apis';
import { NamespaceContext } from 'src/lib/KubeflowClient';
import { mockResizeObserver, testBestPractices } from 'src/TestUtils';
import { CommonTestWrapper } from 'src/TestWrapper';
import { queryKeys } from 'src/hooks/queryKeys';
import * as DynamicFlow from 'src/lib/v2/DynamicFlow';
import { convertYamlToV2PipelineSpec } from 'src/lib/v2/WorkflowUtils';
import { PageProps } from './Page';
import { RunDetailsView, RunDetailsViewProps } from './RunDetailsView';
import { ThemeProvider } from 'src/components/shell/ThemeProvider';
import v2YamlTemplateString from 'src/data/test/lightweight_python_functions_v2_pipeline_rev.yaml?raw';
import { readFileSync } from 'node:fs';
import { loopSpec, loopTasks } from 'src/data/test/groupedFlow';
import { layerNodeId } from 'src/lib/v2/GroupedFlow';

function render(ui: ReactNode) {
  return rtlRender(ui, { wrapper: ThemeProvider });
}

const tensorboardYaml = readFileSync(
  `${__dirname}/../../../test/frontend-integration-test/tensorboard-example.yaml`,
  'utf8',
);

vi.mock('src/components/Editor', () => ({
  default: ({ value }: { value?: string }) => <pre data-testid='Editor'>{value}</pre>,
}));

testBestPractices();
describe('RunDetailsV2', () => {
  const RUN_ID = '1';
  const TEST_PIPELINE_SPEC = convertYamlToV2PipelineSpec(v2YamlTemplateString);

  let updateBannerSpy: any;
  let updateDialogSpy: any;
  let updateSnackbarSpy: any;
  let updateToolbarSpy: any;
  let navigateSpy: any;

  function deferred<T>() {
    let resolve!: (value: T) => void;
    const promise = new Promise<T>((resolvePromise) => {
      resolve = resolvePromise;
    });
    return { promise, resolve };
  }

  function generateProps(): PageProps & { parsedPipelineSpec: PipelineSpec } {
    const pageProps: PageProps = {
      navigate: navigateSpy,
      location: '' as any,
      params: {
        [RouteParams.runId]: RUN_ID,
      },
      toolbarProps: { actions: {}, breadcrumbs: [], pageTitle: '' },
      updateBanner: updateBannerSpy,
      updateDialog: updateDialogSpy,
      updateSnackbar: updateSnackbarSpy,
      updateToolbar: updateToolbarSpy,
    };
    return Object.assign(pageProps, {
      gkeMetadata: {},
      parsedPipelineSpec: TEST_PIPELINE_SPEC,
    });
  }
  const TEST_RUN: V2Run = {
    created_at: new Date(2018, 8, 5, 4, 3, 2),
    scheduled_at: new Date(2018, 8, 6, 4, 3, 2),
    finished_at: new Date(2018, 8, 7, 4, 3, 2),
    description: 'test run description',
    experiment_id: 'some-experiment-id',
    run_id: 'test-run-id',
    display_name: 'test run',
    pipeline_spec: {
      pipeline_id: 'some-pipeline-id',
      pipelineInfo: { name: 'native-test-pipeline' },
    },
    runtime_config: { parameters: { param1: 'value1' } },
    state: V2RuntimeState.SUCCEEDED,
  };
  const TEST_EXPERIMENT: V2Experiment = {
    created_at: '2021-01-24T18:03:08Z',
    description: 'All runs will be grouped here.',
    experiment_id: 'some-experiment-id',
    display_name: 'Default',
    storage_state: V2ExperimentStorageState.AVAILABLE,
  };
  const TEST_TASKS: V2PipelineTask[] = [
    {
      task_id: 'root-task',
      run_id: RUN_ID,
      name: 'root',
      type: PipelineTaskTaskType.ROOT,
      state: PipelineTaskTaskState.SUCCEEDED,
    },
    {
      task_id: 'preprocess-task',
      parent_task_id: 'root-task',
      run_id: RUN_ID,
      name: 'preprocess',
      display_name: 'preprocess',
      type: PipelineTaskTaskType.RUNTIME,
      state: PipelineTaskTaskState.SUCCEEDED,
    },
    {
      task_id: 'train-task',
      parent_task_id: 'root-task',
      run_id: RUN_ID,
      name: 'train',
      display_name: 'train',
      type: PipelineTaskTaskType.RUNTIME,
      state: PipelineTaskTaskState.SUCCEEDED,
      outputs: {
        artifacts: [
          {
            artifact_key: 'model',
            artifacts: [
              {
                artifact_id: 'model-artifact',
                name: 'model',
                type: ArtifactArtifactType.Model,
                uri: 's3://pipeline-root/model',
              },
            ],
          },
        ],
      },
    },
  ];

  function RoutedRunDetails(props: RunDetailsViewProps) {
    const location = useLocation();
    const navigate = useNavigate();
    return (
      <>
        <nav aria-label='Test history'>
          <button onClick={() => navigate(-1)}>History back</button>
          <button onClick={() => navigate(1)}>History forward</button>
        </nav>
        <output data-testid='location'>{JSON.stringify(location)}</output>
        <RunDetailsView {...props} location={location} navigate={navigate} />
      </>
    );
  }

  function renderRoutedRunDetails(
    search = '',
    run = TEST_RUN,
    parsedPipelineSpec = TEST_PIPELINE_SPEC,
  ) {
    return render(
      <MemoryRouter
        initialEntries={[
          {
            pathname: '/runs/details/1',
            search,
            hash: '#inspect',
            state: { from: 'runs' },
          },
        ]}
      >
        <QueryClientProvider
          client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
        >
          <RoutedRunDetails
            {...generateProps()}
            parsedPipelineSpec={parsedPipelineSpec}
            pipeline_job={v2YamlTemplateString}
            run={run}
          />
        </QueryClientProvider>
      </MemoryRouter>,
    );
  }

  it('links inline definitions and source schedules while explaining absent metadata', async () => {
    renderRoutedRunDetails('?tab=details', {
      ...TEST_RUN,
      description: '',
      recurring_run_id: 'schedule/1',
      runtime_config: { parameters: {} },
    });
    expect(
      await screen.findByRole('link', { name: TEST_PIPELINE_SPEC.pipelineInfo!.name }),
    ).toHaveAttribute('href', `/pipelines/details/?fromRun=${TEST_RUN.run_id}`);
    expect(screen.getByRole('link', { name: 'schedule/1' })).toHaveAttribute(
      'href',
      '/recurringrun/details/schedule%2F1',
    );
    expect(screen.getByText('No description')).toBeInTheDocument();
    expect(screen.queryByText('Run parameters')).not.toBeInTheDocument();
  });

  function renderRunDetailsWithSearch(search: string) {
    const props = generateProps();
    const renderPage = (nextSearch: string) => (
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={TEST_RUN}
          {...props}
          location={{ pathname: `/runs/details/${RUN_ID}`, search: nextSearch } as any}
        />
      </CommonTestWrapper>
    );
    const view = render(renderPage(search));
    return {
      rerenderWithSearch: (nextSearch: string) => view.rerender(renderPage(nextSearch)),
    };
  }

  function renderOrphanTaskFallback() {
    const linkedTask: V2PipelineTask = {
      task_id: 'orphan-task',
      name: 'orphan',
      run_id: RUN_ID,
      scope_path: 'root.missing.orphan',
      state: PipelineTaskTaskState.SUCCEEDED,
      type: PipelineTaskTaskType.RUNTIME,
    };
    vi.spyOn(Apis.runServiceApiV2, 'tasks').mockResolvedValue({ tasks: [linkedTask] });
    const props = generateProps();
    const renderPage = (search: string) => (
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={TEST_RUN}
          {...props}
          location={{ pathname: `/runs/details/${RUN_ID}`, search } as any}
        />
      </CommonTestWrapper>
    );
    const view = render(renderPage('?task=orphan-task'));
    return {
      rerenderWithSearch: (search: string) => view.rerender(renderPage(search)),
    };
  }

  beforeEach(() => {
    localStorage.clear();
    mockResizeObserver();
    // AutoSizer measures the DOM bounds after the resize notification.
    vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockReturnValue(
      new DOMRect(0, 0, 800, 600),
    );
    vi.stubGlobal(
      'matchMedia',
      vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() })),
    );

    updateBannerSpy = vi.fn();
    updateDialogSpy = vi.fn();
    updateSnackbarSpy = vi.fn();
    updateToolbarSpy = vi.fn();
    navigateSpy = vi.fn();

    vi.spyOn(Apis.runServiceApiV2, 'tasks').mockResolvedValue({ tasks: TEST_TASKS });
    vi.spyOn(Apis.experimentServiceApiV2, 'getExperiment').mockResolvedValue(TEST_EXPERIMENT);
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it.each(['kubeflow', ''])(
    'renders TensorBoard controls with artifact namespace %j',
    async (namespace) => {
      vi.mocked(Apis.runServiceApiV2.tasks).mockResolvedValue({
        tasks: [
          TEST_TASKS[0],
          {
            ...TEST_TASKS[1],
            name: 'tensorboard-metadata',
            display_name: 'tensorboard-metadata',
            outputs: {
              artifacts: [
                {
                  artifact_key: 'mlpipeline_ui_metadata',
                  artifacts: [
                    {
                      artifact_id: 'tensorboard-metadata',
                      type: ArtifactArtifactType.Artifact,
                      name: 'mlpipeline_ui_metadata',
                      namespace,
                      uri: 'minio://mlpipeline/v2/artifacts/tensorboard/mlpipeline_ui_metadata',
                    },
                  ],
                },
              ],
            },
          },
        ],
      });
      vi.spyOn(Apis, 'readFile').mockResolvedValue(
        JSON.stringify({
          outputs: [
            {
              type: 'tensorboard',
              source: 'gs://ml-pipeline-dataset/tensorboard-train',
            },
          ],
        }),
      );
      const getTensorboard = vi.spyOn(Apis, 'getTensorboardApp').mockResolvedValue({
        proxyPath: '',
        tfVersion: '',
        image: '',
      });
      render(
        <CommonTestWrapper>
          <NamespaceContext.Provider value={undefined}>
            <RunDetailsView
              {...generateProps()}
              pipeline_job={tensorboardYaml}
              parsedPipelineSpec={convertYamlToV2PipelineSpec(tensorboardYaml)}
              run={TEST_RUN}
            />
          </NamespaceContext.Provider>
        </CommonTestWrapper>,
      );
      await waitFor(() =>
        expect(document.querySelector('.react-flow__node-ARTIFACT')).not.toBeNull(),
      );
      fireEvent.click(document.querySelector('.react-flow__node-ARTIFACT')!);
      fireEvent.click(await screen.findByText('Visualization', { exact: true }));
      await screen.findByRole('button', { name: 'Start Tensorboard' });
      expect(getTensorboard).toHaveBeenCalledWith(
        'gs://ml-pipeline-dataset/tensorboard-train',
        namespace,
      );
    },
  );

  it('renders the graph canvas without a top border', async () => {
    render(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={TEST_RUN}
          {...generateProps()}
        ></RunDetailsView>
      </CommonTestWrapper>,
    );
    const canvas = screen.getByTestId('DagCanvas');
    expect(canvas).toBeInTheDocument();
    expect(canvas.parentElement!.style.borderTop).toBe('');
  });

  it('opens the correct iteration task from an expanded loop without changing scope', async () => {
    vi.mocked(Apis.runServiceApiV2.tasks).mockResolvedValue({ tasks: loopTasks });
    render(
      <CommonTestWrapper>
        <RunDetailsView
          {...generateProps()}
          parsedPipelineSpec={loopSpec}
          pipeline_job={JSON.stringify(PipelineSpec.toJSON(loopSpec))}
          run={{ ...TEST_RUN, state: V2RuntimeState.RUNNING }}
        />
      </CommonTestWrapper>,
    );
    const nodeId = layerNodeId(['root', 'sweep', 'sweep.1'], 'task.train');
    await waitFor(() =>
      expect(document.querySelector(`[data-id='${nodeId}']`)).toBeInTheDocument(),
    );
    fireEvent.click(document.querySelector(`[data-id='${nodeId}']`)!);
    fireEvent.click(await screen.findByText('Task Details'));
    await screen.findByText('train-1');
    expect(document.querySelector(`[data-id='${nodeId}']`)).toHaveClass('selected');
    expect(
      screen.getByRole('button', { name: 'Collapse Hyperparameter sweep' }),
    ).toBeInTheDocument();
    expect(navigateSpy).not.toHaveBeenCalled();
  });

  it('reveals a deep-linked iteration beyond the default limit without leaving the root graph', async () => {
    // This navigation regression needs eleven iterations, but not the shared
    // fixture's artifact/evaluation graph repeated inside every iteration.
    const spec = PipelineSpec.fromPartial({
      pipelineInfo: loopSpec.pipelineInfo,
      deploymentSpec: loopSpec.deploymentSpec,
      root: loopSpec.root,
      components: {
        train: { executorLabel: 'exec-train' },
        prepare: { executorLabel: 'exec-prepare' },
        body: { dag: { tasks: { train: loopSpec.components.body.dag!.tasks.train } } },
      },
    });
    const tasks = loopTasks
      .filter((task) => ['root', 'sweep', 'train-1'].includes(task.task_id!))
      .map((task) => ({
        ...task,
        outputs: undefined,
        type_attributes:
          task.task_id === 'sweep'
            ? { iteration_count: '11' }
            : task.task_id === 'train-1'
              ? { iteration_index: '10' }
              : task.type_attributes,
      }));
    vi.mocked(Apis.runServiceApiV2.tasks).mockResolvedValue({ tasks });
    render(
      <CommonTestWrapper>
        <RunDetailsView
          {...generateProps()}
          location={{ pathname: `/runs/details/${RUN_ID}`, search: '?task=train-1' } as any}
          parsedPipelineSpec={spec}
          pipeline_job={JSON.stringify(PipelineSpec.toJSON(spec))}
          run={{ ...TEST_RUN, state: V2RuntimeState.RUNNING }}
        />
      </CommonTestWrapper>,
    );
    const nodeId = layerNodeId(['root', 'sweep', 'sweep.10'], 'task.train');
    await waitFor(() => expect(screen.getByTestId(`rf__node-${nodeId}`)).toBeInTheDocument());
    expect(screen.getByText('Summarize results')).toBeInTheDocument();
    expect(screen.queryByText('Layers')).not.toBeInTheDocument();
    fireEvent.click(await screen.findByText('Task Details'));
    await screen.findByText('train-1');
    fireEvent.click(screen.getByLabelText('close', { selector: 'button' }));
    expect(screen.getByText('Summarize results')).toBeInTheDocument();
    fireEvent.click(screen.getByText('Hyperparameter sweep'));
    expect(screen.queryByText('Open Sub-DAG')).not.toBeInTheDocument();
    expect(
      screen.getByLabelText('Collapse Hyperparameter sweep', { selector: 'button' }),
    ).toBeInTheDocument();
  });

  it('does not substitute a same-named linked task when selecting a nested task', async () => {
    const spec = PipelineSpec.fromPartial({
      ...loopSpec,
      root: {
        dag: {
          tasks: {
            ...loopSpec.root!.dag!.tasks,
            train: { taskInfo: { name: 'Outer training' }, componentRef: { name: 'train' } },
          },
        },
      },
    });
    vi.mocked(Apis.runServiceApiV2.tasks).mockResolvedValue({
      tasks: [
        ...loopTasks,
        {
          task_id: 'outer-train',
          parent_task_id: 'root',
          name: 'train',
          type: PipelineTaskTaskType.RUNTIME,
        },
      ],
    });
    render(
      <CommonTestWrapper>
        <RunDetailsView
          {...generateProps()}
          location={{ pathname: `/runs/details/${RUN_ID}`, search: '?task=outer-train' } as any}
          parsedPipelineSpec={spec}
          pipeline_job={JSON.stringify(PipelineSpec.toJSON(spec))}
          run={{ ...TEST_RUN, state: V2RuntimeState.RUNNING }}
        />
      </CommonTestWrapper>,
    );
    fireEvent.click(await screen.findByText('Task Details'));
    await screen.findByText('outer-train');
    const nodeId = layerNodeId(['root', 'sweep', 'sweep.1'], 'task.train');
    fireEvent.click(document.querySelector(`[data-id='${nodeId}']`)!);
    // The router spy leaves the old URL in place until navigation completes.
    // Selection must already resolve the clicked instance, not its namesake.
    await screen.findByText('train-1');
    expect(document.querySelector(`[data-id='${nodeId}']`)).toHaveClass('selected');
  });

  it('opens the native task targeted by a related-task link', async () => {
    const props = generateProps();
    props.location = {
      hash: '#logs',
      pathname: `/runs/details/${RUN_ID}`,
      search: '?task=preprocess-task&view=graph',
      state: undefined,
    } as any;

    render(
      <CommonTestWrapper>
        <RunDetailsView pipeline_job={v2YamlTemplateString} run={TEST_RUN} {...props} />
      </CommonTestWrapper>,
    );

    fireEvent.click(await screen.findByText('Task Details'));
    await screen.findByText('preprocess-task');
    await waitFor(() =>
      expect(document.querySelector('[data-id="task.preprocess"]')).toHaveClass('selected'),
    );
    fireEvent.click(screen.getByRole('button', { name: 'close' }));
    expect(navigateSpy).toHaveBeenCalledWith(
      {
        pathname: props.location.pathname,
        hash: props.location.hash,
        search: '?view=graph',
      },
      { replace: true, state: props.location.state },
    );
  });

  it('keeps Run Details usable when a linked task scope is absent from the pipeline spec', async () => {
    renderOrphanTaskFallback();

    expect(
      await screen.findByText(
        'Unable to open the requested pipeline graph. The run page remains available.',
      ),
    ).toBeVisible();
    expect(document.querySelector('[data-id="task.orphan"]')).toHaveClass('selected');
    fireEvent.click(screen.getByText('Task Details'));
    expect(await screen.findByText('orphan-task')).toBeVisible();

    fireEvent.click(screen.getByRole('button', { name: 'close' }));
    await waitFor(() => {
      expect(document.querySelector('[data-id="task.orphan"]')).not.toBeInTheDocument();
      expect(document.querySelector('[data-id="task.preprocess"]')).toBeInTheDocument();
    });
    expect(
      screen.queryByText(
        'Unable to open the requested pipeline graph. The run page remains available.',
      ),
    ).not.toBeInTheDocument();
  });

  it('restores the root graph when browser navigation removes an invalid task link', async () => {
    const { rerenderWithSearch } = renderOrphanTaskFallback();
    await waitFor(() =>
      expect(document.querySelector('[data-id="task.orphan"]')).toHaveClass('selected'),
    );

    rerenderWithSearch('');

    await waitFor(() => {
      expect(document.querySelector('[data-id="task.orphan"]')).not.toBeInTheDocument();
      expect(document.querySelector('[data-id="task.preprocess"]')).toBeInTheDocument();
    });
    expect(
      screen.queryByText(
        'Unable to open the requested pipeline graph. The run page remains available.',
      ),
    ).not.toBeInTheDocument();
  });

  it('restores the root graph when navigation replaces the fallback with an unknown task', async () => {
    const { rerenderWithSearch } = renderOrphanTaskFallback();
    await waitFor(() =>
      expect(document.querySelector('[data-id="task.orphan"]')).toHaveClass('selected'),
    );

    rerenderWithSearch('?task=missing-task');

    await waitFor(() => {
      expect(document.querySelector('[data-id="task.orphan"]')).not.toBeInTheDocument();
      expect(document.querySelector('[data-id="task.preprocess"]')).toBeInTheDocument();
    });
  });

  it('restores the root graph when the fallback node is clicked', async () => {
    renderOrphanTaskFallback();
    const orphanNode = await waitFor(() => {
      const node = document.querySelector('[data-id="task.orphan"]');
      expect(node).toHaveClass('selected');
      return node!;
    });

    fireEvent.click(orphanNode);

    await waitFor(() => {
      expect(document.querySelector('[data-id="task.orphan"]')).not.toBeInTheDocument();
      expect(document.querySelector('[data-id="task.preprocess"]')).toBeInTheDocument();
    });
    expect(navigateSpy).toHaveBeenCalled();
  });

  it('recovers a fallback graph when polling supplies ancestry for the same task ID', async () => {
    const initialTask: V2PipelineTask = {
      task_id: 'delayed-task',
      name: 'orphan',
      run_id: RUN_ID,
      scope_path: 'root.missing.orphan',
      state: PipelineTaskTaskState.RUNNING,
      type: PipelineTaskTaskType.RUNTIME,
    };
    const resolvedTask: V2PipelineTask = {
      ...initialTask,
      name: 'preprocess',
      parent_task_id: 'root-task',
      scope_path: 'root.preprocess',
    };
    vi.spyOn(Apis.runServiceApiV2, 'tasks').mockResolvedValue({ tasks: [initialTask] });
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const props = generateProps();
    props.location = {
      pathname: `/runs/details/${RUN_ID}`,
      search: '?task=delayed-task',
    } as any;

    render(
      <MemoryRouter>
        <QueryClientProvider client={queryClient}>
          <RunDetailsView pipeline_job={v2YamlTemplateString} run={TEST_RUN} {...props} />
        </QueryClientProvider>
      </MemoryRouter>,
    );
    await waitFor(() =>
      expect(document.querySelector('[data-id="task.orphan"]')).toHaveClass('selected'),
    );
    expect(
      screen.getByText(
        'Unable to open the requested pipeline graph. The run page remains available.',
      ),
    ).toBeVisible();

    act(() => {
      queryClient.setQueryData(queryKeys.runTasks(RUN_ID), [TEST_TASKS[0], resolvedTask]);
    });

    await waitFor(() => {
      expect(document.querySelector('[data-id="task.orphan"]')).not.toBeInTheDocument();
      expect(document.querySelector('[data-id="task.preprocess"]')).toHaveClass('selected');
      expect(
        screen.queryByText(
          'Unable to open the requested pipeline graph. The run page remains available.',
        ),
      ).not.toBeInTheDocument();
    });
  });

  it('selects a new task when query-only navigation changes the deep-link target', async () => {
    const { rerenderWithSearch } = renderRunDetailsWithSearch('?task=preprocess-task');
    await waitFor(() =>
      expect(document.querySelector('[data-id="task.preprocess"]')).toHaveClass('selected'),
    );

    rerenderWithSearch('?task=train-task');

    await waitFor(() => {
      expect(document.querySelector('[data-id="task.train"]')).toHaveClass('selected');
      expect(document.querySelector('[data-id="task.preprocess"]')).not.toHaveClass('selected');
    });
  });

  it('clears a deep-linked selection when query-only navigation removes the task target', async () => {
    const { rerenderWithSearch } = renderRunDetailsWithSearch('?task=preprocess-task&view=graph');
    await waitFor(() =>
      expect(document.querySelector('[data-id="task.preprocess"]')).toHaveClass('selected'),
    );

    rerenderWithSearch('?view=graph');

    await waitFor(() => {
      expect(document.querySelector('[data-id="task.preprocess"]')).not.toHaveClass('selected');
    });
  });

  it('preserves a canvas selection when selecting a node clears the task query', async () => {
    const { rerenderWithSearch } = renderRunDetailsWithSearch('?task=preprocess-task');
    await waitFor(() =>
      expect(document.querySelector('[data-id="task.preprocess"]')).toHaveClass('selected'),
    );

    fireEvent.click(document.querySelector('[data-id="task.train"]')!);
    await waitFor(() =>
      expect(document.querySelector('[data-id="task.train"]')).toHaveClass('selected'),
    );
    expect(navigateSpy).toHaveBeenCalledWith(
      {
        pathname: `/runs/details/${RUN_ID}`,
        hash: undefined,
        search: '',
      },
      { replace: true, state: undefined },
    );

    rerenderWithSearch('');
    await act(async () => {});

    expect(document.querySelector('[data-id="task.train"]')).toHaveClass('selected');
    expect(document.querySelector('[data-id="task.preprocess"]')).not.toHaveClass('selected');
  });

  it('clears stale task details when query-only navigation targets an unknown task', async () => {
    const { rerenderWithSearch } = renderRunDetailsWithSearch('?task=preprocess-task');
    await waitFor(() =>
      expect(document.querySelector('[data-id="task.preprocess"]')).toHaveClass('selected'),
    );

    rerenderWithSearch('?task=missing-task');

    await waitFor(() => {
      expect(document.querySelector('[data-id="task.preprocess"]')).not.toHaveClass('selected');
    });
  });

  it('does not expose sub-DAG navigation for a linked root task', async () => {
    const props = generateProps();
    props.location = {
      pathname: `/runs/details/${RUN_ID}`,
      search: '?task=root-task',
    } as any;

    render(
      <CommonTestWrapper>
        <RunDetailsView pipeline_job={v2YamlTemplateString} run={TEST_RUN} {...props} />
      </CommonTestWrapper>,
    );

    expect(await screen.findByText('Task Details')).toBeVisible();
    expect(screen.queryByText('Open Sub-DAG')).toBeNull();
  });

  it('keeps runtime flow elements stable across same-props rerenders', async () => {
    const reconcileRuntimeFlowElementsSpy = vi.spyOn(DynamicFlow, 'reconcileRuntimeFlowElements');
    const props = generateProps();

    const view = render(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={TEST_RUN}
          {...props}
        ></RunDetailsView>
      </CommonTestWrapper>,
    );

    await waitFor(() => expect(reconcileRuntimeFlowElementsSpy).toHaveBeenCalled());
    const callCountAfterLoad = reconcileRuntimeFlowElementsSpy.mock.calls.length;

    view.rerender(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={TEST_RUN}
          {...props}
        ></RunDetailsView>
      </CommonTestWrapper>,
    );

    await act(async () => {});
    expect(reconcileRuntimeFlowElementsSpy).toHaveBeenCalledTimes(callCountAfterLoad);
  });

  it('preserves task identity when a poll returns byte-equivalent timestamps', async () => {
    vi.useFakeTimers();
    const reconcileRuntimeFlowElementsSpy = vi.spyOn(DynamicFlow, 'reconcileRuntimeFlowElements');
    const tasksSpy = vi.spyOn(Apis.runServiceApiV2, 'tasks').mockImplementation(async () => ({
      tasks: TEST_TASKS.map((task) => ({
        ...task,
        create_time: new Date('2026-08-14T12:00:00Z'),
      })),
    }));
    const runningRun = {
      ...TEST_RUN,
      finished_at: undefined,
      state: V2RuntimeState.RUNNING,
    };

    render(
      <CommonTestWrapper>
        <RunDetailsView pipeline_job={v2YamlTemplateString} run={runningRun} {...generateProps()} />
      </CommonTestWrapper>,
    );
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(reconcileRuntimeFlowElementsSpy).toHaveBeenCalled();
    const reconciliationsAfterLoad = reconcileRuntimeFlowElementsSpy.mock.calls.length;

    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(tasksSpy).toHaveBeenCalledTimes(2);
    expect(reconcileRuntimeFlowElementsSpy).toHaveBeenCalledTimes(reconciliationsAfterLoad);
    reconcileRuntimeFlowElementsSpy.mockRestore();
    vi.useRealTimers();
  });

  it('Shows error banner when tasks cannot be retrieved', async () => {
    vi.spyOn(Apis.runServiceApiV2, 'tasks').mockRejectedValue(
      new Error('Task service unavailable'),
    );

    render(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={TEST_RUN}
          {...generateProps()}
        ></RunDetailsView>
      </CommonTestWrapper>,
    );

    await waitFor(() =>
      expect(updateBannerSpy).toHaveBeenLastCalledWith(
        expect.objectContaining({
          additionalInfo: 'Task service unavailable',
          message: 'Cannot get tasks for this run. Refresh the page to try again.',
          mode: 'error',
        }),
      ),
    );
  });

  it('Shows experiment warning banner when experiment fetch fails and task fetch succeeds', async () => {
    vi.spyOn(Apis.experimentServiceApiV2, 'getExperiment').mockRejectedValue(
      new Error('Experiment not found'),
    );

    render(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={TEST_RUN}
          {...generateProps()}
        ></RunDetailsView>
      </CommonTestWrapper>,
    );

    await waitFor(() =>
      expect(updateBannerSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          additionalInfo: 'Experiment not found',
          message: 'Error: failed to retrieve experiment details.',
          mode: 'warning',
        }),
      ),
    );
  });

  it('waits for the experiment namespace before reading logs while task details remain available', async () => {
    const pendingExperiment = deferred<V2Experiment>();
    vi.spyOn(Apis.experimentServiceApiV2, 'getExperiment').mockReturnValue(
      pendingExperiment.promise,
    );
    vi.spyOn(Apis.runServiceApiV2, 'tasks').mockResolvedValue({
      tasks: TEST_TASKS.map((task) =>
        task.name === 'preprocess'
          ? { ...task, pods: [{ name: 'preprocess-pod', type: PipelineTaskTaskPodType.EXECUTOR }] }
          : task,
      ),
    });
    const getPodLogsSpy = vi.spyOn(Apis, 'getPodLogs').mockResolvedValue('resolved namespace logs');
    render(
      <CommonTestWrapper>
        <RunDetailsView pipeline_job={v2YamlTemplateString} run={TEST_RUN} {...generateProps()} />
      </CommonTestWrapper>,
    );
    fireEvent.click(await screen.findByText('preprocess'));
    fireEvent.click(await screen.findByRole('tab', { name: 'Task Details', exact: true }));
    expect(await screen.findByText('preprocess-task')).toBeVisible();
    fireEvent.click(screen.getByRole('tab', { name: 'Logs', exact: true }));
    expect(await screen.findByText('Loading experiment namespace…')).toBeVisible();
    expect(getPodLogsSpy).not.toHaveBeenCalled();

    await act(async () => pendingExperiment.resolve({ ...TEST_EXPERIMENT, namespace: 'team-a' }));
    expect(await screen.findByText('resolved namespace logs')).toBeVisible();
    expect(getPodLogsSpy).toHaveBeenCalledExactlyOnceWith(
      RUN_ID,
      'preprocess-pod',
      'team-a',
      expect.any(String),
      expect.objectContaining({ aborted: false }),
    );
    expect(screen.queryByText('Loading experiment namespace…')).not.toBeInTheDocument();
  });

  it.each([
    'selected namespace',
    'no experiment',
    'empty experiment namespace',
    'failed experiment',
  ])('preserves log fallback for %s', async (scenario) => {
    const pendingExperiment = deferred<V2Experiment>();
    const getExperimentSpy = vi.spyOn(Apis.experimentServiceApiV2, 'getExperiment');
    if (scenario === 'selected namespace')
      getExperimentSpy.mockReturnValue(pendingExperiment.promise);
    else if (scenario === 'failed experiment')
      getExperimentSpy.mockRejectedValue(new Error('Experiment unavailable'));
    vi.spyOn(Apis.runServiceApiV2, 'tasks').mockResolvedValue({
      tasks: TEST_TASKS.map((task) =>
        task.name === 'preprocess'
          ? { ...task, pods: [{ name: 'preprocess-pod', type: PipelineTaskTaskPodType.EXECUTOR }] }
          : task,
      ),
    });
    const getPodLogsSpy = vi.spyOn(Apis, 'getPodLogs').mockResolvedValue('fallback logs');
    render(
      <NamespaceContext.Provider value={scenario === 'selected namespace' ? 'team-a' : undefined}>
        <CommonTestWrapper>
          <RunDetailsView
            pipeline_job={v2YamlTemplateString}
            run={
              scenario === 'no experiment' ? { ...TEST_RUN, experiment_id: undefined } : TEST_RUN
            }
            {...generateProps()}
          />
        </CommonTestWrapper>
      </NamespaceContext.Provider>,
    );
    fireEvent.click(await screen.findByText('preprocess'));
    fireEvent.click(await screen.findByRole('tab', { name: 'Logs', exact: true }));
    expect(await screen.findByText('fallback logs')).toBeVisible();
    expect(getPodLogsSpy).toHaveBeenCalledExactlyOnceWith(
      RUN_ID,
      'preprocess-pod',
      scenario === 'selected namespace' ? 'team-a' : '',
      expect.any(String),
      expect.objectContaining({ aborted: false }),
    );
    expect(screen.queryByText('Loading experiment namespace…')).not.toBeInTheDocument();
    if (scenario === 'no experiment') expect(getExperimentSpy).not.toHaveBeenCalled();
    if (scenario === 'selected namespace') {
      await act(async () => pendingExperiment.resolve({ ...TEST_EXPERIMENT, namespace: 'team-a' }));
      expect(getPodLogsSpy).toHaveBeenCalledTimes(1);
    }
  });

  it('uses the selected namespace for pod logs when experiment lookup fails', async () => {
    vi.spyOn(Apis.experimentServiceApiV2, 'getExperiment').mockRejectedValue(
      new Error('Experiment not found'),
    );
    vi.spyOn(Apis.runServiceApiV2, 'tasks').mockResolvedValue({
      tasks: TEST_TASKS.map((task) =>
        task.name === 'preprocess'
          ? {
              ...task,
              create_time: new Date('2026-08-12T12:00:00Z'),
              pods: [{ name: 'preprocess-pod', type: PipelineTaskTaskPodType.EXECUTOR }],
            }
          : task,
      ),
    });
    const getPodLogsSpy = vi.spyOn(Apis, 'getPodLogs').mockResolvedValue('live logs');

    render(
      <NamespaceContext.Provider value='team-a'>
        <CommonTestWrapper>
          <RunDetailsView
            pipeline_job={v2YamlTemplateString}
            run={TEST_RUN}
            {...generateProps()}
          ></RunDetailsView>
        </CommonTestWrapper>
      </NamespaceContext.Provider>,
    );

    fireEvent.click(await screen.findByText('preprocess'));
    fireEvent.click(await screen.findByText('Logs'));

    await waitFor(() =>
      expect(getPodLogsSpy).toHaveBeenCalledWith(
        RUN_ID,
        'preprocess-pod',
        'team-a',
        '2026-08-12',
        expect.objectContaining({ aborted: false }),
      ),
    );
  });

  it('Shows task error banner even when experiment also fails (task error takes precedence)', async () => {
    vi.spyOn(Apis.runServiceApiV2, 'tasks').mockRejectedValue(
      new Error('Task service unavailable'),
    );
    vi.spyOn(Apis.experimentServiceApiV2, 'getExperiment').mockRejectedValue(
      new Error('Experiment not found'),
    );

    render(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={TEST_RUN}
          {...generateProps()}
        ></RunDetailsView>
      </CommonTestWrapper>,
    );

    await waitFor(() =>
      expect(updateBannerSpy).toHaveBeenLastCalledWith(
        expect.objectContaining({
          message: 'Cannot get tasks for this run. Refresh the page to try again.',
          mode: 'error',
        }),
      ),
    );
  });

  it('Does not clear experiment warning when task fetch succeeds after experiment fails', async () => {
    vi.spyOn(Apis.experimentServiceApiV2, 'getExperiment').mockRejectedValue(
      new Error('Experiment not found'),
    );

    render(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={TEST_RUN}
          {...generateProps()}
        ></RunDetailsView>
      </CommonTestWrapper>,
    );

    // Wait for both queries to settle — the last banner call should be the experiment warning,
    // not a clear ({}) from the task success path.
    await waitFor(() =>
      expect(updateBannerSpy).toHaveBeenLastCalledWith(
        expect.objectContaining({
          message: 'Error: failed to retrieve experiment details.',
          mode: 'warning',
        }),
      ),
    );
  });

  it('Shows no banner when tasks and experiment load', async () => {
    render(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={TEST_RUN}
          {...generateProps()}
        ></RunDetailsView>
      </CommonTestWrapper>,
    );

    await waitFor(() => expect(updateBannerSpy).toHaveBeenLastCalledWith({}));
  });

  it('shows cached run data with an inline warning when a run refresh fails', async () => {
    const props = generateProps();
    const view = render(
      <CommonTestWrapper>
        <ThemeProvider>
          <RunDetailsView
            pipeline_job={v2YamlTemplateString}
            run={TEST_RUN}
            runRefreshError={new Error('Run service unavailable')}
            {...props}
          />
        </ThemeProvider>
      </CommonTestWrapper>,
    );

    await screen.findByText(
      'Unable to refresh this run. The last known run state is still shown. Refresh the page to try again.',
    );
    fireEvent.click(screen.getByRole('button', { name: 'Details' }));
    await screen.findByText('Run service unavailable');

    view.rerender(
      <CommonTestWrapper>
        <ThemeProvider>
          <RunDetailsView pipeline_job={v2YamlTemplateString} run={TEST_RUN} {...props} />
        </ThemeProvider>
      </CommonTestWrapper>,
    );

    expect(
      screen.queryByText(
        'Unable to refresh this run. The last known run state is still shown. Refresh the page to try again.',
      ),
    ).not.toBeInTheDocument();
  });

  it.each([false, true])(
    'uses navigation origin for breadcrumbs (from experiment: %s)',
    async (fromExperiment) => {
      const getRunSpy = vi.spyOn(Apis.runServiceApiV2, 'getRun');
      getRunSpy.mockResolvedValue(TEST_RUN);
      const getExperimentSpy = vi.spyOn(Apis.experimentServiceApiV2, 'getExperiment');
      getExperimentSpy.mockResolvedValue(TEST_EXPERIMENT);

      await act(async () => {
        render(
          <CommonTestWrapper>
            <RunDetailsView
              pipeline_job={v2YamlTemplateString}
              run={TEST_RUN}
              {...generateProps()}
              location={{
                ...generateProps().location,
                state: fromExperiment ? { fromExperimentId: TEST_EXPERIMENT.experiment_id } : null,
              }}
            ></RunDetailsView>
          </CommonTestWrapper>,
        );
      });

      await waitFor(() =>
        expect(updateToolbarSpy).toHaveBeenCalledWith(
          expect.objectContaining({
            pageTitleTooltip: 'test run',
          }),
        ),
      );
      await waitFor(() =>
        expect(updateToolbarSpy).toHaveBeenCalledWith(
          expect.objectContaining({
            breadcrumbs: fromExperiment
              ? [
                  { displayName: 'Experiments', href: RoutePage.EXPERIMENTS },
                  { displayName: 'Default', href: '/experiments/details/some-experiment-id' },
                ]
              : [{ displayName: 'Runs', href: RoutePage.RUNS }],
          }),
        ),
      );
    },
  );

  it('keeps metadata in Detail and the run name before status in the compact header', async () => {
    renderRoutedRunDetails();
    expect(screen.queryByLabelText('Run summary')).not.toBeInTheDocument();
    await waitFor(() =>
      expect(updateToolbarSpy).toHaveBeenCalledWith(
        expect.objectContaining({ pageTitleTooltip: 'test run' }),
      ),
    );
    const title = updateToolbarSpy.mock.calls.find(([props]) => props.pageTitle)?.[0].pageTitle;
    const header = render(<>{title}</>);
    const name = header.getByText('test run');
    expect(name.nextElementSibling).toHaveTextContent('Succeeded');
    expect(header.getByText(/^(Elapsed|Since created) /)).toBeInTheDocument();
    await userEvent.click(screen.getByRole('tab', { name: 'Details', exact: true }));
    expect(screen.getByLabelText('Run summary')).toHaveTextContent('Pipeline');
    expect(screen.getByRole('region', { name: 'Run details' })).toHaveTextContent('Run ID');
  });

  it('shows top bar buttons', async () => {
    const getRunSpy = vi.spyOn(Apis.runServiceApiV2, 'getRun');
    getRunSpy.mockResolvedValue(TEST_RUN);
    const getExperimentSpy = vi.spyOn(Apis.experimentServiceApiV2, 'getExperiment');
    getExperimentSpy.mockResolvedValue(TEST_EXPERIMENT);

    await act(async () => {
      render(
        <CommonTestWrapper>
          <RunDetailsView
            pipeline_job={v2YamlTemplateString}
            run={TEST_RUN}
            {...generateProps()}
          ></RunDetailsView>
        </CommonTestWrapper>,
      );
    });

    await waitFor(() =>
      expect(updateToolbarSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          actions: expect.objectContaining({
            archive: expect.objectContaining({ disabled: false, title: 'Archive' }),
            retry: expect.objectContaining({ disabled: true, title: 'Retry' }),
            terminateRun: expect.objectContaining({ disabled: true, title: 'Terminate' }),
            cloneRun: expect.objectContaining({ disabled: false, title: 'Clone run' }),
          }),
        }),
      ),
    );
  });

  it('derives the terminate action from the current run state', async () => {
    const props = generateProps();
    const runningRun = { ...TEST_RUN, state: V2RuntimeState.RUNNING };
    const succeededRun = { ...TEST_RUN, state: V2RuntimeState.SUCCEEDED };
    const view = render(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={runningRun}
          {...props}
        ></RunDetailsView>
      </CommonTestWrapper>,
    );
    const getLatestTerminateDisabled = () => {
      const actionUpdates = updateToolbarSpy.mock.calls.filter(([update]: any[]) => update.actions);
      return actionUpdates[actionUpdates.length - 1]?.[0].actions.terminateRun.disabled;
    };

    await waitFor(() => expect(getLatestTerminateDisabled()).toBe(false));

    view.rerender(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={succeededRun}
          {...props}
        ></RunDetailsView>
      </CommonTestWrapper>,
    );
    await waitFor(() => expect(getLatestTerminateDisabled()).toBe(true));

    view.rerender(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={runningRun}
          {...props}
        ></RunDetailsView>
      </CommonTestWrapper>,
    );
    await waitFor(() => expect(getLatestTerminateDisabled()).toBe(false));
  });

  it('reconciles tasks only after the polling owner discovers the retried run', async () => {
    const onRetryStarted = vi.fn();
    const tasksSpy = vi.mocked(Apis.runServiceApiV2.tasks);
    vi.spyOn(Apis.runServiceApiV2, 'retryRun').mockResolvedValue({});
    const props = generateProps();
    const view = render(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          onRetryStarted={onRetryStarted}
          run={{ ...TEST_RUN, state: V2RuntimeState.FAILED }}
          {...props}
        />
      </CommonTestWrapper>,
    );
    await waitFor(() => expect(tasksSpy).toHaveBeenCalledTimes(1));

    const getRetryAction = () => {
      const actionUpdates = updateToolbarSpy.mock.calls.filter(([update]: any[]) => update.actions);
      return actionUpdates.at(-1)?.[0].actions.retry.action;
    };
    await waitFor(() => expect(getRetryAction()).toBeDefined());
    getRetryAction()();
    const confirmButton = updateDialogSpy.mock.calls
      .at(-1)?.[0]
      .buttons.find((button: { text: string }) => button.text === 'Retry');
    await confirmButton.onClick();

    expect(onRetryStarted).toHaveBeenCalledTimes(1);
    expect(tasksSpy).toHaveBeenCalledTimes(1);

    view.rerender(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          onRetryStarted={onRetryStarted}
          retryTaskState={{ version: 1 }}
          run={{ ...TEST_RUN, state: V2RuntimeState.FAILED }}
          {...props}
        />
      </CommonTestWrapper>,
    );
    await waitFor(() => expect(tasksSpy).toHaveBeenCalledTimes(2));
  });

  it('recovers retry task reconciliation and bounds terminal intermediate snapshots', async () => {
    vi.useFakeTimers();
    const tasksSpy = vi.mocked(Apis.runServiceApiV2.tasks);
    const unfinishedTasks = TEST_TASKS.map((task) =>
      task.task_id === 'preprocess-task' ? { ...task, state: PipelineTaskTaskState.RUNNING } : task,
    );
    tasksSpy
      .mockRejectedValueOnce(new Error('Task service unavailable'))
      .mockResolvedValueOnce({ tasks: unfinishedTasks })
      .mockResolvedValue({ tasks: TEST_TASKS });

    render(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          retryTaskState={{ version: 1 }}
          run={{ ...TEST_RUN, state: V2RuntimeState.FAILED }}
          {...generateProps()}
        />
      </CommonTestWrapper>,
    );
    await act(async () => vi.advanceTimersByTimeAsync(0));
    expect(tasksSpy).toHaveBeenCalledTimes(1);

    await act(async () => vi.advanceTimersByTimeAsync(10_000));
    expect(tasksSpy).toHaveBeenCalledTimes(2);

    await act(async () => vi.advanceTimersByTimeAsync(10_000));
    expect(tasksSpy).toHaveBeenCalledTimes(3);

    await act(async () => vi.advanceTimersByTimeAsync(20_000));
    expect(tasksSpy).toHaveBeenCalledTimes(3);
  });

  it('bounds terminal task reconciliation when every task request fails', async () => {
    vi.useFakeTimers();
    const tasksSpy = vi
      .mocked(Apis.runServiceApiV2.tasks)
      .mockRejectedValue(new Error('Task service unavailable'));

    render(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={{ ...TEST_RUN, state: V2RuntimeState.FAILED }}
          {...generateProps()}
        />
      </CommonTestWrapper>,
    );
    await act(async () => vi.advanceTimersByTimeAsync(0));
    expect(tasksSpy).toHaveBeenCalledTimes(1);

    await act(async () => vi.advanceTimersByTimeAsync(10_000));
    expect(tasksSpy).toHaveBeenCalledTimes(2);

    await act(async () => vi.advanceTimersByTimeAsync(10_000));
    expect(tasksSpy).toHaveBeenCalledTimes(3);

    await act(async () => vi.advanceTimersByTimeAsync(20_000));
    expect(tasksSpy).toHaveBeenCalledTimes(3);
  });

  it('allows two unfinished retry snapshots before accepting the finished tasks', async () => {
    vi.useFakeTimers();
    const tasksSpy = vi.mocked(Apis.runServiceApiV2.tasks);
    const unfinishedTasks = TEST_TASKS.map((task) =>
      task.task_id === 'preprocess-task' ? { ...task, state: PipelineTaskTaskState.RUNNING } : task,
    );
    tasksSpy
      .mockResolvedValueOnce({ tasks: unfinishedTasks })
      .mockResolvedValueOnce({ tasks: unfinishedTasks })
      .mockResolvedValue({ tasks: TEST_TASKS });

    render(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          retryTaskState={{ version: 1 }}
          run={{ ...TEST_RUN, state: V2RuntimeState.FAILED }}
          {...generateProps()}
        />
      </CommonTestWrapper>,
    );
    await act(async () => vi.advanceTimersByTimeAsync(0));
    expect(tasksSpy).toHaveBeenCalledTimes(1);

    await act(async () => vi.advanceTimersByTimeAsync(10_000));
    expect(tasksSpy).toHaveBeenCalledTimes(2);

    await act(async () => vi.advanceTimersByTimeAsync(10_000));
    expect(tasksSpy).toHaveBeenCalledTimes(3);

    await act(async () => vi.advanceTimersByTimeAsync(20_000));
    expect(tasksSpy).toHaveBeenCalledTimes(3);
  });

  it('does not accept a terminal task snapshot from before the retry', async () => {
    vi.useFakeTimers();
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const retryRefreshVersion = 1;
    const refreshedTasks = TEST_TASKS.map((task) =>
      task.task_id === 'preprocess-task'
        ? {
            ...task,
            state_history: [
              ...(task.state_history || []),
              {
                state: PipelineTaskTaskState.RUNNING,
                update_time: new Date('2026-08-15T12:00:00Z'),
              },
              {
                state: PipelineTaskTaskState.SUCCEEDED,
                update_time: new Date('2026-08-15T12:00:01Z'),
              },
            ],
          }
        : task,
    );
    const tasksSpy = vi
      .mocked(Apis.runServiceApiV2.tasks)
      .mockResolvedValueOnce({ tasks: TEST_TASKS })
      .mockResolvedValue({ tasks: refreshedTasks });

    render(
      <MemoryRouter>
        <QueryClientProvider client={queryClient}>
          <RunDetailsView
            pipeline_job={v2YamlTemplateString}
            retryTaskState={{ version: retryRefreshVersion, preRetryTasks: TEST_TASKS }}
            run={{ ...TEST_RUN, state: V2RuntimeState.FAILED }}
            {...generateProps()}
          />
        </QueryClientProvider>
      </MemoryRouter>,
    );
    await act(async () => vi.advanceTimersByTimeAsync(0));
    expect(tasksSpy).toHaveBeenCalledTimes(1);

    await act(async () => vi.advanceTimersByTimeAsync(10_000));
    expect(tasksSpy).toHaveBeenCalledTimes(2);
    await act(async () => vi.advanceTimersByTimeAsync(20_000));
    expect(tasksSpy).toHaveBeenCalledTimes(2);
  });

  it('does not count a cancelled task request as an accepted reconciliation snapshot', async () => {
    vi.useFakeTimers();
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const firstRequest = deferred<{ tasks: V2PipelineTask[] }>();
    const replacementRequest = deferred<{ tasks: V2PipelineTask[] }>();
    const unfinishedTasks = TEST_TASKS.map((task) =>
      task.task_id === 'preprocess-task' ? { ...task, state: PipelineTaskTaskState.RUNNING } : task,
    );
    const tasksSpy = vi.mocked(Apis.runServiceApiV2.tasks);
    tasksSpy
      .mockReturnValueOnce(firstRequest.promise)
      .mockReturnValueOnce(replacementRequest.promise)
      .mockResolvedValue({ tasks: TEST_TASKS });
    const taskQueryKey = queryKeys.runTasks(RUN_ID, 1);

    render(
      <MemoryRouter>
        <QueryClientProvider client={queryClient}>
          <RunDetailsView
            pipeline_job={v2YamlTemplateString}
            retryTaskState={{ version: 1 }}
            run={{ ...TEST_RUN, state: V2RuntimeState.FAILED }}
            {...generateProps()}
          />
        </QueryClientProvider>
      </MemoryRouter>,
    );
    await act(async () => vi.advanceTimersByTimeAsync(0));
    expect(tasksSpy).toHaveBeenCalledTimes(1);

    await act(async () => queryClient.cancelQueries({ queryKey: taskQueryKey }));
    let replacementRefetch!: Promise<void>;
    act(() => {
      replacementRefetch = queryClient.refetchQueries({ queryKey: taskQueryKey });
    });
    expect(tasksSpy).toHaveBeenCalledTimes(2);

    firstRequest.resolve({ tasks: unfinishedTasks });
    replacementRequest.resolve({ tasks: unfinishedTasks });
    await act(async () => replacementRefetch);

    await act(async () => vi.advanceTimersByTimeAsync(10_000));
    expect(tasksSpy).toHaveBeenCalledTimes(3);
  });

  it('refetches a fresh cached task snapshot when mounting a terminal run', async () => {
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: Infinity } },
    });
    queryClient.setQueryData(queryKeys.runTasks(RUN_ID), TEST_TASKS);
    const tasksSpy = vi.mocked(Apis.runServiceApiV2.tasks);

    render(
      <MemoryRouter>
        <QueryClientProvider client={queryClient}>
          <RunDetailsView pipeline_job={v2YamlTemplateString} run={TEST_RUN} {...generateProps()} />
        </QueryClientProvider>
      </MemoryRouter>,
    );

    await waitFor(() => expect(tasksSpy).toHaveBeenCalled());
  });

  it('continues terminal task reconciliation after remounting with unfinished cached tasks', async () => {
    vi.useFakeTimers();
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const unfinishedTasks = TEST_TASKS.map((task) =>
      task.task_id === 'preprocess-task' ? { ...task, state: PipelineTaskTaskState.RUNNING } : task,
    );
    queryClient.setQueryData(queryKeys.runTasks(RUN_ID), unfinishedTasks);
    const tasksSpy = vi
      .mocked(Apis.runServiceApiV2.tasks)
      .mockResolvedValueOnce({ tasks: unfinishedTasks })
      .mockResolvedValueOnce({ tasks: unfinishedTasks })
      .mockResolvedValue({ tasks: TEST_TASKS });
    const props = generateProps();

    const firstView = render(
      <MemoryRouter>
        <QueryClientProvider client={queryClient}>
          <RunDetailsView pipeline_job={v2YamlTemplateString} run={TEST_RUN} {...props} />
        </QueryClientProvider>
      </MemoryRouter>,
    );
    await act(async () => vi.advanceTimersByTimeAsync(0));
    expect(tasksSpy).toHaveBeenCalledTimes(1);
    firstView.unmount();

    render(
      <MemoryRouter>
        <QueryClientProvider client={queryClient}>
          <RunDetailsView pipeline_job={v2YamlTemplateString} run={TEST_RUN} {...props} />
        </QueryClientProvider>
      </MemoryRouter>,
    );
    await act(async () => vi.advanceTimersByTimeAsync(0));
    expect(tasksSpy).toHaveBeenCalledTimes(2);

    await act(async () => vi.advanceTimersByTimeAsync(10_000));
    expect(tasksSpy).toHaveBeenCalledTimes(3);
  });

  it('continues terminal reconciliation after a cached terminal snapshot fails to refresh', async () => {
    vi.useFakeTimers();
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    queryClient.setQueryData(queryKeys.runTasks(RUN_ID), TEST_TASKS);
    const tasksSpy = vi
      .mocked(Apis.runServiceApiV2.tasks)
      .mockRejectedValueOnce(new Error('temporary task outage'))
      .mockResolvedValue({ tasks: TEST_TASKS });

    render(
      <MemoryRouter>
        <QueryClientProvider client={queryClient}>
          <RunDetailsView
            pipeline_job={v2YamlTemplateString}
            run={{ ...TEST_RUN, state: V2RuntimeState.SUCCEEDED }}
            {...generateProps()}
          />
        </QueryClientProvider>
      </MemoryRouter>,
    );
    await act(async () => vi.advanceTimersByTimeAsync(0));
    expect(tasksSpy).toHaveBeenCalledTimes(1);

    await act(async () => vi.advanceTimersByTimeAsync(10_000));
    expect(tasksSpy).toHaveBeenCalledTimes(2);

    await act(async () => vi.advanceTimersByTimeAsync(20_000));
    expect(tasksSpy).toHaveBeenCalledTimes(2);
  });

  it('keeps cached task data in the graph when a background refresh fails', async () => {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    queryClient.setQueryData(queryKeys.runTasks(RUN_ID), TEST_TASKS);
    vi.mocked(Apis.runServiceApiV2.tasks).mockRejectedValue(new Error('temporary task outage'));
    const reconcileSpy = vi.spyOn(DynamicFlow, 'reconcileRuntimeFlowElements');

    render(
      <MemoryRouter>
        <QueryClientProvider client={queryClient}>
          <RunDetailsView pipeline_job={v2YamlTemplateString} run={TEST_RUN} {...generateProps()} />
        </QueryClientProvider>
      </MemoryRouter>,
    );

    await waitFor(() =>
      expect(updateBannerSpy).toHaveBeenCalledWith(
        expect.objectContaining({ additionalInfo: 'temporary task outage', mode: 'error' }),
      ),
    );
    expect(reconcileSpy).toHaveBeenCalledWith(
      expect.anything(),
      expect.anything(),
      TEST_TASKS,
      expect.anything(),
    );
  });

  it('refetches tasks once when an active run becomes terminal', async () => {
    const tasksSpy = vi.spyOn(Apis.runServiceApiV2, 'tasks');
    const props = generateProps();
    const runningRun = { ...TEST_RUN, state: V2RuntimeState.RUNNING };
    const succeededRun = { ...TEST_RUN, state: V2RuntimeState.SUCCEEDED };
    const view = render(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={runningRun}
          {...props}
        ></RunDetailsView>
      </CommonTestWrapper>,
    );

    await waitFor(() => expect(tasksSpy).toHaveBeenCalledTimes(1));

    view.rerender(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={succeededRun}
          {...props}
        ></RunDetailsView>
      </CommonTestWrapper>,
    );
    await waitFor(() => expect(tasksSpy).toHaveBeenCalledTimes(2));

    view.rerender(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={succeededRun}
          {...props}
        ></RunDetailsView>
      </CommonTestWrapper>,
    );
    await act(async () => {});
    expect(tasksSpy).toHaveBeenCalledTimes(2);
  });

  it('bounds unfinished task reconciliation after an active run becomes terminal', async () => {
    vi.useFakeTimers();
    const reconcileSpy = vi.spyOn(DynamicFlow, 'reconcileRuntimeFlowElements');
    const tasksSpy = vi.mocked(Apis.runServiceApiV2.tasks);
    const unfinishedTasks = TEST_TASKS.map((task) =>
      task.task_id === 'preprocess-task' ? { ...task, state: PipelineTaskTaskState.RUNNING } : task,
    );
    tasksSpy
      .mockResolvedValueOnce({ tasks: unfinishedTasks })
      .mockResolvedValueOnce({ tasks: unfinishedTasks })
      .mockResolvedValueOnce({ tasks: unfinishedTasks })
      .mockResolvedValue({ tasks: TEST_TASKS });
    const props = generateProps();
    const runningRun = { ...TEST_RUN, state: V2RuntimeState.RUNNING };
    const failedRun = { ...TEST_RUN, state: V2RuntimeState.FAILED };
    const view = render(
      <CommonTestWrapper>
        <RunDetailsView pipeline_job={v2YamlTemplateString} run={runningRun} {...props} />
      </CommonTestWrapper>,
    );
    await act(async () => vi.advanceTimersByTimeAsync(0));
    expect(tasksSpy).toHaveBeenCalledTimes(1);

    view.rerender(
      <CommonTestWrapper>
        <RunDetailsView pipeline_job={v2YamlTemplateString} run={failedRun} {...props} />
      </CommonTestWrapper>,
    );
    await act(async () => vi.advanceTimersByTimeAsync(0));
    expect(tasksSpy).toHaveBeenCalledTimes(2);
    expect((reconcileSpy.mock.lastCall?.[3] as { runIsTerminal?: boolean }).runIsTerminal).toBe(
      false,
    );

    await act(async () => vi.advanceTimersByTimeAsync(10_000));
    expect(tasksSpy).toHaveBeenCalledTimes(3);

    await act(async () => vi.advanceTimersByTimeAsync(10_000));
    expect(tasksSpy).toHaveBeenCalledTimes(4);
    expect((reconcileSpy.mock.lastCall?.[3] as { runIsTerminal?: boolean }).runIsTerminal).toBe(
      true,
    );

    await act(async () => vi.advanceTimersByTimeAsync(20_000));
    expect(tasksSpy).toHaveBeenCalledTimes(4);
  });

  it('summarizes runtime tasks only after all task pages load', async () => {
    const nextPage = deferred<{ tasks: V2PipelineTask[] }>();
    vi.mocked(Apis.runServiceApiV2.tasks)
      .mockResolvedValueOnce({ tasks: [TEST_TASKS[0]], next_page_token: 'page-2' })
      .mockReturnValueOnce(nextPage.promise);
    render(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={TEST_RUN}
          {...generateProps()}
          location={{ ...generateProps().location, search: '?tab=details' }}
        />
      </CommonTestWrapper>,
    );
    const summary = screen.getByLabelText('Run summary');
    await waitFor(() => expect(Apis.runServiceApiV2.tasks).toHaveBeenCalledTimes(2));
    expect(summary).toHaveTextContent('Loading…');
    await act(async () => nextPage.resolve({ tasks: TEST_TASKS.slice(1) }));
    expect(summary).toHaveTextContent('2 done · 0 failed · 0 running · 0 skipped');
  });

  it.each(['', 'timeline', 'waterfall'])(
    'opens failed task logs from tab=%s while preserving navigation context',
    async (tab) => {
      vi.mocked(Apis.runServiceApiV2.tasks).mockResolvedValue({
        tasks: TEST_TASKS.map((task) => ({
          ...task,
          state: PipelineTaskTaskState.FAILED,
          status_metadata: { message: 'Native task failed' },
        })),
      });
      const props = generateProps();
      props.location = {
        pathname: '/runs/details/1',
        search: `?view=graph${tab ? `&tab=${tab}` : ''}`,
        hash: '#inspect',
        state: { from: 'runs' },
      } as any;
      const page = () => (
        <CommonTestWrapper>
          <RunDetailsView
            pipeline_job={v2YamlTemplateString}
            run={{ ...TEST_RUN, state: V2RuntimeState.FAILED }}
            {...props}
          />
        </CommonTestWrapper>
      );
      const view = render(page());
      if (tab) {
        expect(screen.getByRole('tab', { name: 'Timeline', exact: true })).toHaveAttribute(
          'aria-selected',
          'true',
        );
      }
      const failure = await screen.findByRole('alert');
      expect(failure).toHaveTextContent('Task preprocess failed');
      expect(failure).toHaveTextContent('Native task failed');
      expect(failure).toHaveTextContent('1 other failed runtime tasks');
      await userEvent.click(within(failure).getByRole('button', { name: 'View logs' }));
      expect(navigateSpy).toHaveBeenLastCalledWith(
        {
          pathname: '/runs/details/1',
          search: '?view=graph&task=preprocess-task',
          hash: '#inspect',
        },
        { state: { from: 'runs' } },
      );
      props.location = { ...props.location, search: navigateSpy.mock.lastCall[0].search };
      view.rerender(page());
      expect(screen.getByRole('tab', { name: 'Graph', exact: true })).toHaveAttribute(
        'aria-selected',
        'true',
      );
      expect(await screen.findByRole('tab', { name: 'Logs', exact: true })).toHaveAttribute(
        'aria-selected',
        'true',
      );
      expect(
        screen.queryByRole('table', { name: 'Component timeline timings' }),
      ).not.toBeInTheDocument();
    },
  );

  it('does not offer runtime logs for a structural failure or a task that recovered', async () => {
    vi.mocked(Apis.runServiceApiV2.tasks).mockResolvedValue({
      tasks: [
        { ...TEST_TASKS[0], state: PipelineTaskTaskState.FAILED },
        {
          ...TEST_TASKS[1],
          state: PipelineTaskTaskState.SUCCEEDED,
          state_history: [
            { state: PipelineTaskTaskState.FAILED, error: { message: 'Old failure' } },
          ],
        },
      ],
    });
    render(
      <CommonTestWrapper>
        <RunDetailsView
          pipeline_job={v2YamlTemplateString}
          run={{ ...TEST_RUN, state: V2RuntimeState.FAILED }}
          {...generateProps()}
          location={{ ...generateProps().location, search: '?tab=details' }}
        />
      </CommonTestWrapper>,
    );
    await waitFor(() =>
      expect(screen.getByLabelText('Run summary')).toHaveTextContent('1 done · 0 failed'),
    );
    expect(screen.queryByRole('button', { name: 'View logs' })).not.toBeInTheDocument();
    expect(screen.queryByText('Old failure')).not.toBeInTheDocument();
  });

  describe('topbar tabs', () => {
    const navigationSpec: PipelineSpec = {
      pipelineInfo: { name: 'navigation' },
      root: { dag: { tasks: {} } },
    };
    it.each([
      ['', 'Graph'],
      ['timeline', 'Timeline'],
      ['waterfall', 'Timeline'],
      ['details', 'Details'],
      ['spec', 'Pipeline spec'],
      ['unknown', 'Graph'],
    ])('uses the URL tab=%s on initial load', async (tab, label) => {
      renderRoutedRunDetails(`?tab=${tab}`, TEST_RUN, navigationSpec);
      expect(screen.getByRole('tab', { name: label, exact: true })).toHaveAttribute(
        'aria-selected',
        'true',
      );
      if (tab === 'spec') await screen.findByTestId('spec-ir');
    });

    it.each([
      ['Timeline', 'timeline'],
      ['Details', 'details'],
      ['Pipeline spec', 'spec'],
    ])('restores %s through router back and forward navigation', async (name, tab) => {
      renderRoutedRunDetails('?view=graph&context=retained', TEST_RUN, navigationSpec);
      const tabs = within(screen.getByLabelText('Run inspection'));
      const history = within(screen.getByLabelText('Test history'));
      await act(async () => {
        fireEvent.click(tabs.getByRole('tab', { name, exact: true }));
      });
      expect(tabs.getByRole('tab', { name, exact: true })).toHaveAttribute('aria-selected', 'true');
      if (tab === 'spec') await screen.findByTestId('spec-ir');
      await act(async () => {
        fireEvent.click(history.getByRole('button', { name: 'History back' }));
      });
      expect(tabs.getByRole('tab', { name: 'Graph', exact: true })).toHaveAttribute(
        'aria-selected',
        'true',
      );
      expect(JSON.parse(screen.getByTestId('location').textContent!)).toMatchObject({
        pathname: '/runs/details/1',
        search: '?view=graph&context=retained',
        hash: '#inspect',
        state: { from: 'runs' },
      });
      await act(async () => {
        fireEvent.click(history.getByRole('button', { name: 'History forward' }));
      });
      expect(tabs.getByRole('tab', { name, exact: true })).toHaveAttribute('aria-selected', 'true');
      expect(JSON.parse(screen.getByTestId('location').textContent!)).toMatchObject({
        pathname: '/runs/details/1',
        search: `?view=graph&context=retained&tab=${tab}`,
        hash: '#inspect',
        state: { from: 'runs' },
      });
    });

    it('opens a Timeline task in Graph and preserves navigation context and history', async () => {
      renderRoutedRunDetails('?view=graph&tab=timeline');
      await screen.findByRole('table', { name: 'Component timeline timings' });
      await userEvent.click(screen.getByRole('button', { name: 'train', exact: true }));
      await userEvent.click(screen.getByRole('button', { name: 'Open task in graph' }));
      expect(screen.getByRole('tab', { name: 'Graph', exact: true })).toHaveAttribute(
        'aria-selected',
        'true',
      );
      expect(JSON.parse(screen.getByTestId('location').textContent!)).toMatchObject({
        search: '?view=graph&task=train-task',
        hash: '#inspect',
        state: { from: 'runs' },
      });
      await userEvent.click(screen.getByRole('button', { name: 'History back' }));
      expect(screen.getByRole('tab', { name: 'Timeline', exact: true })).toHaveAttribute(
        'aria-selected',
        'true',
      );
    });

    it.each(['timeline', 'details', 'spec'])(
      'opens failed task logs from %s through the router',
      async (tab) => {
        vi.mocked(Apis.runServiceApiV2.tasks).mockResolvedValue({
          tasks: TEST_TASKS.map((task) => ({
            ...task,
            state: PipelineTaskTaskState.FAILED,
          })),
        });
        renderRoutedRunDetails(`?view=graph&tab=${tab}`, {
          ...TEST_RUN,
          state: V2RuntimeState.FAILED,
        });
        await userEvent.click(await screen.findByRole('button', { name: 'View logs' }));
        expect(screen.getByRole('tab', { name: 'Graph', exact: true })).toHaveAttribute(
          'aria-selected',
          'true',
        );
        expect(await screen.findByRole('tab', { name: 'Logs', exact: true })).toHaveAttribute(
          'aria-selected',
          'true',
        );
        expect(JSON.parse(screen.getByTestId('location').textContent!)).toMatchObject({
          search: '?view=graph&task=preprocess-task',
          hash: '#inspect',
          state: { from: 'runs' },
        });
        await userEvent.click(screen.getByRole('button', { name: 'History back' }));
        expect(JSON.parse(screen.getByTestId('location').textContent!).search).toBe(
          `?view=graph&tab=${tab}`,
        );
      },
    );

    it.each(['timeline', 'waterfall'])(
      'opens Timeline from the %s URL using existing task data',
      async (tab) => {
        renderRunDetailsWithSearch(`?tab=${tab}`);
        expect(
          await screen.findByRole('table', { name: 'Component timeline timings' }),
        ).toBeInTheDocument();
        expect(screen.getByRole('tab', { name: 'Timeline', exact: true })).toBeInTheDocument();
        expect(
          screen.queryByRole('button', { name: 'Waterfall', exact: true }),
        ).not.toBeInTheDocument();
      },
    );

    it('opens Timeline and navigates back to a component in the graph', async () => {
      const { rerenderWithSearch } = renderRunDetailsWithSearch('');
      await userEvent.click(screen.getByRole('tab', { name: 'Timeline', exact: true }));
      expect(navigateSpy).toHaveBeenLastCalledWith(
        { pathname: '/runs/details/1', search: '?tab=timeline', hash: undefined },
        { state: undefined },
      );
      rerenderWithSearch('?tab=timeline');
      await screen.findByRole('table', { name: 'Component timeline timings' });
      await userEvent.click(screen.getByRole('button', { name: 'train', exact: true }));
      await userEvent.click(screen.getByRole('button', { name: 'Open task in graph' }));
      expect(navigateSpy).toHaveBeenLastCalledWith(
        { pathname: '/runs/details/1', search: '?task=train-task', hash: undefined },
        { state: undefined },
      );
    });

    it('switches to Detail tab', async () => {
      render(
        <CommonTestWrapper>
          <RoutedRunDetails
            pipeline_job={v2YamlTemplateString}
            run={TEST_RUN}
            {...generateProps()}
          ></RoutedRunDetails>
        </CommonTestWrapper>,
      );

      await userEvent.click(screen.getByRole('tab', { name: 'Details' }));
      const details = within(screen.getByRole('region', { name: 'Run details' }));

      details.getByText('Run details');
      details.getByText('Run ID');
      details.getByText('Workflow name');
      details.getByText('Status');
      details.getByText('Description');
      details.getByText('Created at');
      details.getByText('Started at');
      details.getByText('Finished at');
      details.getByText('Duration');
    });

    it('shows content in Detail tab', async () => {
      render(
        <CommonTestWrapper>
          <RoutedRunDetails
            pipeline_job={v2YamlTemplateString}
            run={TEST_RUN}
            {...generateProps()}
          ></RoutedRunDetails>
        </CommonTestWrapper>,
      );

      await userEvent.click(screen.getByRole('tab', { name: 'Details' }));
      const details = within(screen.getByRole('region', { name: 'Run details' }));

      details.getByText('test-run-id'); // 'Run ID'
      details.getByText('test run'); // 'Workflow name'
      details.getByText('test run description'); // 'Description'
      details.getByText('9/5/2018, 4:03:02 AM'); //'Created at'
      details.getByText('9/6/2018, 4:03:02 AM'); // 'Started at'
      details.getByText('9/7/2018, 4:03:02 AM'); // 'Finished at'
      details.getByText('48:00:00'); // 'Duration'
    });

    it('handles no creation time', async () => {
      const noCreateTimeRun: V2Run = {
        // created_at: new Date(2018, 8, 5, 4, 3, 2),
        scheduled_at: new Date(2018, 8, 6, 4, 3, 2),
        finished_at: new Date(2018, 8, 7, 4, 3, 2),
        experiment_id: 'some-experiment-id',
        run_id: 'test-run-id',
        display_name: 'test run',
        description: 'test run description',
        state: V2RuntimeState.SUCCEEDED,
      };
      render(
        <CommonTestWrapper>
          <RoutedRunDetails
            pipeline_job={v2YamlTemplateString}
            run={noCreateTimeRun}
            {...generateProps()}
          ></RoutedRunDetails>
        </CommonTestWrapper>,
      );

      await userEvent.click(screen.getByRole('tab', { name: 'Details' }));
      const details = within(screen.getByRole('region', { name: 'Run details' }));

      expect(details.getAllByText('-').length).toEqual(2); // create time and duration are empty.
    });

    it('handles no finish time', async () => {
      const noFinsihTimeRun: V2Run = {
        created_at: new Date(2018, 8, 5, 4, 3, 2),
        scheduled_at: new Date(2018, 8, 6, 4, 3, 2),
        // finished_at: new Date(2018, 8, 7, 4, 3, 2),
        experiment_id: 'some-experiment-id',
        run_id: 'test-run-id',
        display_name: 'test run',
        description: 'test run description',
        state: V2RuntimeState.SUCCEEDED,
      };
      render(
        <CommonTestWrapper>
          <RoutedRunDetails
            pipeline_job={v2YamlTemplateString}
            run={noFinsihTimeRun}
            {...generateProps()}
          ></RoutedRunDetails>
        </CommonTestWrapper>,
      );

      await userEvent.click(screen.getByRole('tab', { name: 'Details' }));
      const details = within(screen.getByRole('region', { name: 'Run details' }));

      expect(details.getAllByText('-').length).toEqual(2); // finish time and duration are empty.
    });

    it('shows actual retry start time from state_history when RUNNING entry has update_time', async () => {
      const retryTime = new Date(2018, 8, 8, 4, 3, 2);
      const runWithHistory: V2Run = {
        ...TEST_RUN,
        scheduled_at: new Date(2018, 8, 6, 4, 3, 2),
        state_history: [
          { state: V2RuntimeState.RUNNING, update_time: new Date(2018, 8, 6, 4, 3, 2) },
          { state: V2RuntimeState.FAILED, update_time: new Date(2018, 8, 6, 5, 0, 0) },
          { state: V2RuntimeState.RUNNING, update_time: retryTime },
        ],
      };
      render(
        <CommonTestWrapper>
          <RoutedRunDetails
            pipeline_job={v2YamlTemplateString}
            run={runWithHistory}
            {...generateProps()}
          ></RoutedRunDetails>
        </CommonTestWrapper>,
      );

      await userEvent.click(screen.getByRole('tab', { name: 'Details' }));
      const details = within(screen.getByRole('region', { name: 'Run details' }));

      details.getByText(retryTime.toLocaleString());
      details.getByText('Scheduled at');
    });

    it('falls back to scheduled_at when RUNNING entry has no update_time', async () => {
      const scheduledTime = new Date(2018, 8, 6, 4, 3, 2);
      const runWithNoUpdateTime: V2Run = {
        ...TEST_RUN,
        scheduled_at: scheduledTime,
        state_history: [{ state: V2RuntimeState.RUNNING, update_time: undefined }],
      };
      render(
        <CommonTestWrapper>
          <RoutedRunDetails
            pipeline_job={v2YamlTemplateString}
            run={runWithNoUpdateTime}
            {...generateProps()}
          ></RoutedRunDetails>
        </CommonTestWrapper>,
      );

      await userEvent.click(screen.getByRole('tab', { name: 'Details' }));
      const details = within(screen.getByRole('region', { name: 'Run details' }));

      details.getByText(scheduledTime.toLocaleString());
      expect(details.queryByText('Scheduled at')).toBeNull();
    });

    it('does not show Scheduled at row when actual start equals scheduled_at', async () => {
      const sameTime = new Date(2018, 8, 6, 4, 3, 2);
      const runSameTime: V2Run = {
        ...TEST_RUN,
        scheduled_at: sameTime,
        state_history: [{ state: V2RuntimeState.RUNNING, update_time: sameTime }],
      };
      render(
        <CommonTestWrapper>
          <RoutedRunDetails
            pipeline_job={v2YamlTemplateString}
            run={runSameTime}
            {...generateProps()}
          ></RoutedRunDetails>
        </CommonTestWrapper>,
      );

      await userEvent.click(screen.getByRole('tab', { name: 'Details' }));
      const details = within(screen.getByRole('region', { name: 'Run details' }));

      expect(details.queryByText('Scheduled at')).toBeNull();
    });

    it('shows run parameters', async () => {
      render(
        <CommonTestWrapper>
          <RoutedRunDetails
            pipeline_job={v2YamlTemplateString}
            run={TEST_RUN}
            {...generateProps()}
          ></RoutedRunDetails>
        </CommonTestWrapper>,
      );

      await userEvent.click(screen.getByText('Details'));

      screen.getByText('param1'); // 'Parameter name'
      screen.getByText('value1'); // 'Parameter value'
    });

    it('switches to Pipeline Spec tab', async () => {
      render(
        <CommonTestWrapper>
          <RoutedRunDetails
            pipeline_job={v2YamlTemplateString}
            run={TEST_RUN}
            {...generateProps()}
          ></RoutedRunDetails>
        </CommonTestWrapper>,
      );

      await userEvent.click(screen.getByText('Pipeline spec'));
      await screen.findByTestId('spec-ir');
    });

    it('shows Execution Sidepanel', async () => {
      const getRunSpy = vi.spyOn(Apis.runServiceApiV2, 'getRun');
      getRunSpy.mockResolvedValue(TEST_RUN);
      const getExperimentSpy = vi.spyOn(Apis.experimentServiceApiV2, 'getExperiment');
      getExperimentSpy.mockResolvedValue(TEST_EXPERIMENT);

      render(
        <CommonTestWrapper>
          <RunDetailsView
            pipeline_job={v2YamlTemplateString}
            run={TEST_RUN}
            {...generateProps()}
          ></RunDetailsView>
        </CommonTestWrapper>,
      );

      // Default view has no side panel.
      expect(screen.queryByText('Input/Output')).toBeNull();
      expect(screen.queryByText('Task Details')).toBeNull();

      // Select execution to open side panel.
      // Use fireEvent: user-event v14 creates events with non-configurable view, which breaks
      // d3-drag (@xyflow/react) when event.view is null in jsdom.
      fireEvent.click(screen.getByText('preprocess'));
      screen.getByText('Input/Output');
      screen.getByText('Task Details');

      // Close side panel.
      fireEvent.click(screen.getByLabelText('close'));
      expect(screen.queryByText('Input/Output')).toBeNull();
      expect(screen.queryByText('Task Details')).toBeNull();
    });

    it('shows Artifact Sidepanel', async () => {
      const getRunSpy = vi.spyOn(Apis.runServiceApiV2, 'getRun');
      getRunSpy.mockResolvedValue(TEST_RUN);
      const getExperimentSpy = vi.spyOn(Apis.experimentServiceApiV2, 'getExperiment');
      getExperimentSpy.mockResolvedValue(TEST_EXPERIMENT);

      render(
        <CommonTestWrapper>
          <RunDetailsView
            pipeline_job={v2YamlTemplateString}
            run={TEST_RUN}
            {...generateProps()}
          ></RunDetailsView>
        </CommonTestWrapper>,
      );

      // Default view has no side panel.
      expect(screen.queryByText('Artifact Info')).toBeNull();
      expect(screen.queryByText('Visualization')).toBeNull();

      // Select artifact to open side panel.
      // Use fireEvent: user-event v14 creates events with non-configurable view, which breaks
      // d3-drag (@xyflow/react) when event.view is null in jsdom.
      await waitFor(() => expect(updateBannerSpy).toHaveBeenLastCalledWith({}));
      fireEvent.click(screen.getByText('model'));
      expect(screen.getAllByText('Artifact Info')).toHaveLength(2);
      screen.getByText('Visualization');

      // Close side panel.
      fireEvent.click(screen.getByLabelText('close'));
      expect(screen.queryByText('Artifact Info')).toBeNull();
      expect(screen.queryByText('Visualization')).toBeNull();
    });
  });
});
