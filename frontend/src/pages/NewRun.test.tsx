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

import { stableMuiSnapshotFragment } from 'src/testUtils/muiSnapshot';
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import * as React from 'react';
import { NewRun } from 'src/pages/NewRun';
import TestUtils, { flushPromisesInAct, invokeAndFlush } from 'src/TestUtils';
import { dataTransferWithFiles } from 'src/testUtils/dataTransfer';
import { PageProps } from 'src/pages/Page';
import { Apis } from 'src/lib/Apis';
import { RoutePage, RouteParams, QUERY_PARAMS } from 'src/components/Router';
import { ApiExperiment, ApiListExperimentsResponse } from 'src/apis/experiment';
import {
  ApiListPipelinesResponse,
  ApiListPipelineVersionsResponse,
  ApiPipeline,
  ApiPipelineVersion,
} from 'src/apis/pipeline';
import { ApiResourceType, ApiRunDetail, ApiParameter, ApiRelationship } from 'src/apis/run';
import { MemoryRouter } from 'react-router';
import { logger } from 'src/lib/Utils';
import { NamespaceContext } from 'src/lib/KubeflowClient';
import { CommonTestWrapper } from 'src/TestWrapper';
import { ApiFilter, PredicateOp } from 'src/apis/filter';
import { ApiExperimentStorageState } from 'src/apis/experiment';
import { ApiJob, ApiTrigger } from 'src/apis/job';
import { vi } from 'vitest';

class TestNewRun extends NewRun {
  public static triggerOverride: ApiTrigger | null = null;

  public constructor(props: PageProps) {
    super(props);
    if (TestNewRun.triggerOverride) {
      this.state = {
        ...this.state,
        trigger: TestNewRun.triggerOverride,
      };
    }
  }

  public _experimentSelectorClosed = super._experimentSelectorClosed;
  public _pipelineSelectorClosed = super._pipelineSelectorClosed;
  public _pipelineVersionSelectorClosed = super._pipelineVersionSelectorClosed;
  public _updateRecurringRunState = super._updateRecurringRunState;
  public _handleParamChange = super._handleParamChange;
}

function fillRequiredFields(instance: TestNewRun) {
  instance.handleChange('runName')({
    target: { value: 'test run name' },
  });
}

type NewRunState = TestNewRun['state'];

class DomWrapper {
  private _elements: HTMLElement[];

  public constructor(elements: HTMLElement[]) {
    this._elements = elements;
  }

  public static fromSelector(container: HTMLElement, selector: string): DomWrapper {
    const normalized = normalizeSelector(selector);
    return new DomWrapper(Array.from(container.querySelectorAll(normalized)) as HTMLElement[]);
  }

  public at(index: number): DomWrapper {
    if (!this._elements[index]) {
      throw new Error(`No element found at index ${index}`);
    }
    return new DomWrapper([this._elements[index]]);
  }

  public exists(): boolean {
    return this._elements.length > 0;
  }

  public hostNodes(): DomWrapper {
    return this;
  }

  public props(): HTMLElement {
    return this._getFirst();
  }

  public simulate(eventName: 'click' | 'change', eventData?: any): void {
    const element = this._getFirst();
    if (eventName === 'click') {
      fireEvent.click(element, eventData);
      return;
    }
    if (eventName === 'change') {
      fireEvent.change(element, eventData);
      return;
    }
    throw new Error(`Unsupported event: ${eventName}`);
  }

  private _getFirst(): HTMLElement {
    if (!this._elements.length) {
      throw new Error('No elements found for selector');
    }
    return this._elements[0];
  }
}

class NewRunWrapper {
  private _instance: TestNewRun;
  private _renderResult: ReturnType<typeof render>;

  public constructor(instance: TestNewRun, renderResult: ReturnType<typeof render>) {
    this._instance = instance;
    this._renderResult = renderResult;
  }

  public instance(): TestNewRun {
    return this._instance;
  }

  public state<K extends keyof NewRunState>(key?: K): NewRunState | NewRunState[K] {
    const state = this._instance.state;
    return key ? state[key] : state;
  }

  public setState(state: Partial<NewRunState>): void {
    act(() => {
      this._instance.setState(state);
    });
  }

  public find(selector: string): DomWrapper {
    return DomWrapper.fromSelector(this._renderResult.baseElement as HTMLElement, selector);
  }

  public unmount(): void {
    this._renderResult.unmount();
  }

  public getRenderResult(): ReturnType<typeof render> {
    return this._renderResult;
  }
}

function normalizeSelector(selector: string): string {
  if (selector.startsWith('BusyButton#')) {
    return `#${selector.split('#')[1]}`;
  }
  if (selector.startsWith('TextField#') && selector.includes(' Button')) {
    const id = selector.slice('TextField#'.length).split(' ')[0];
    return `#${id} button`;
  }
  return selector;
}

async function renderNewRunElement(
  element: React.ReactElement,
  { wrapInCommonWrapper = false }: { wrapInCommonWrapper?: boolean } = {},
): Promise<NewRunWrapper> {
  const newRunRef = React.createRef<TestNewRun>();
  const elementWithRef = React.cloneElement(element, { ref: newRunRef });
  const content = wrapInCommonWrapper ? (
    <CommonTestWrapper>{elementWithRef}</CommonTestWrapper>
  ) : (
    <MemoryRouter>{elementWithRef}</MemoryRouter>
  );
  const result = render(content);
  await flushPromisesInAct();
  if (!newRunRef.current) {
    throw new Error('NewRun instance is not available');
  }
  return new NewRunWrapper(newRunRef.current, result);
}

async function clickAndFlush(element: HTMLElement): Promise<void> {
  await invokeAndFlush(() => {
    fireEvent.click(element);
  });
}

async function simulateAndFlush(
  wrapper: DomWrapper,
  eventName: 'click' | 'change',
  eventData?: any,
): Promise<void> {
  await invokeAndFlush(() => {
    wrapper.simulate(eventName, eventData);
  });
}

async function setStateAndFlush(
  wrapper: NewRunWrapper,
  state: Partial<NewRunState>,
): Promise<void> {
  await invokeAndFlush(() => {
    wrapper.instance().setState(state);
  });
}

async function updateFieldAndFlush(
  instance: TestNewRun,
  field: string,
  value: string,
): Promise<void> {
  await invokeAndFlush(() => {
    instance.handleChange(field)({
      target: { value },
    } as React.ChangeEvent<HTMLInputElement>);
  });
}

async function updateRecurringRunStateAndFlush(
  instance: TestNewRun,
  isRecurring: boolean,
): Promise<void> {
  await invokeAndFlush(() => {
    instance._updateRecurringRunState(isRecurring);
  });
}

async function updateParamAndFlush(
  instance: TestNewRun,
  index: number,
  value: string,
): Promise<void> {
  await invokeAndFlush(() => {
    instance._handleParamChange(index, value);
  });
}

describe('NewRun', () => {
  let tree: NewRunWrapper | undefined;

  const consoleErrorSpy = vi.spyOn(console, 'error');
  const startJobSpy = vi.spyOn(Apis.jobServiceApi, 'createJob');
  const startRunSpy = vi.spyOn(Apis.runServiceApi, 'createRun');
  const getExperimentSpy = vi.spyOn(Apis.experimentServiceApi, 'getExperiment');
  const listExperimentsSpy = vi.spyOn(Apis.experimentServiceApi, 'listExperiments');
  const getPipelineSpy = vi.spyOn(Apis.pipelineServiceApi, 'getPipeline');
  const getPipelineVersionSpy = vi.spyOn(Apis.pipelineServiceApi, 'getPipelineVersion');
  const getRunSpy = vi.spyOn(Apis.runServiceApi, 'getRun');
  const getJobSpy = vi.spyOn(Apis.jobServiceApi, 'getJob');
  const loggerErrorSpy = vi.spyOn(logger, 'error');
  const historyPushSpy = vi.fn();
  const historyReplaceSpy = vi.fn();
  const updateBannerSpy = vi.fn();
  const updateDialogSpy = vi.fn();
  const updateSnackbarSpy = vi.fn();
  const updateToolbarSpy = vi.fn();

  let MOCK_EXPERIMENT = newMockExperiment();
  let MOCK_PIPELINE = newMockPipeline();
  let MOCK_PIPELINE_VERSION = newMockPipelineVersion();
  let MOCK_RUN_DETAIL = newMockRunDetail();
  let MOCK_RUN_WITH_EMBEDDED_PIPELINE = newMockRunWithEmbeddedPipeline();

  let allowPageErrors = false;
  let pageErrorBanners: any[] = [];

  function muteErrors() {
    allowPageErrors = true;
    updateBannerSpy.mockImplementation(() => null);
    loggerErrorSpy.mockImplementation(() => null);
  }

  function newMockExperiment(): ApiExperiment {
    return {
      description: 'mock experiment description',
      id: 'some-mock-experiment-id',
      name: 'some mock experiment name',
    };
  }

  function newMockPipeline(): ApiPipeline {
    return {
      id: 'original-run-pipeline-id',
      name: 'original mock pipeline name',
      display_name: 'original mock pipeline name',
      parameters: [],
      default_version: {
        id: 'original-run-pipeline-version-id',
        name: 'original mock pipeline version name',
        display_name: 'original mock pipeline version name',
      },
    };
  }

  function newMockPipelineWithParameters(): ApiPipeline {
    return {
      id: 'unoriginal-run-pipeline-id',
      name: 'unoriginal mock pipeline name',
      display_name: 'unoriginal mock pipeline name',
      parameters: [
        {
          name: 'set value',
          value: 'abc',
        },
        {
          name: 'empty value',
          value: '',
        },
      ],
      default_version: {
        id: 'original-run-pipeline-version-id',
        name: 'original mock pipeline version name',
        display_name: 'original mock pipeline version name',
      },
    };
  }

  function newMockPipelineVersion(): ApiPipelineVersion {
    return {
      id: 'original-run-pipeline-version-id',
      name: 'original mock pipeline version name',
      display_name: 'original mock pipeline version name',
    };
  }

  function newMockRunDetail(): ApiRunDetail {
    return {
      pipeline_runtime: {
        workflow_manifest: '{}',
      },
      run: {
        id: 'some-mock-run-id',
        name: 'some mock run name',
        service_account: 'pipeline-runner',
        pipeline_spec: {
          pipeline_id: 'original-run-pipeline-id',
          workflow_manifest: '{}',
        },
      },
    };
  }

  function newMockJob(): ApiJob {
    return {
      id: 'job-id1',
      name: 'some mock job name',
      service_account: 'pipeline-runner',
      pipeline_spec: {
        pipeline_id: 'original-run-pipeline-id',
        workflow_manifest: '{}',
      },
      trigger: {
        periodic_schedule: {
          interval_second: '60',
        },
      },
    };
  }

  function newMockRunWithEmbeddedPipeline(): ApiRunDetail {
    const runDetail = newMockRunDetail();
    delete runDetail.run!.pipeline_spec!.pipeline_id;
    runDetail.run!.pipeline_spec!.workflow_manifest =
      '{"metadata": {"name": "embedded"}, "parameters": []}';
    return runDetail;
  }

  function generateProps(): PageProps {
    return {
      history: { push: historyPushSpy, replace: historyReplaceSpy } as any,
      location: {
        pathname: RoutePage.NEW_RUN,
        // TODO: this should be removed once experiments are no longer required to reach this page.
        search: `?${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}`,
      } as any,
      match: '' as any,
      toolbarProps: TestNewRun.prototype.getInitialToolbarState(),
      updateBanner: updateBannerSpy,
      updateDialog: updateDialogSpy,
      updateSnackbar: updateSnackbarSpy,
      updateToolbar: updateToolbarSpy,
    };
  }

  const FIXED_TRIGGER: ApiTrigger = {
    periodic_schedule: {
      start_time: new Date(2026, 0, 17, 23, 58),
      end_time: new Date(2026, 0, 24, 23, 58),
      interval_second: '3600',
    },
  };

  beforeEach(() => {
    vi.clearAllMocks();
    allowPageErrors = false;
    pageErrorBanners = [];
    TestNewRun.triggerOverride = null;

    // TODO: decide this
    // consoleErrorSpy.mockImplementation(() => null);
    startJobSpy.mockImplementation(() => Promise.resolve({ id: 'new-job-id' } as any));
    startRunSpy.mockImplementation(() => ({ id: 'new-run-id' }));
    getExperimentSpy.mockImplementation(() => MOCK_EXPERIMENT);
    listExperimentsSpy.mockImplementation(() => {
      const response: ApiListExperimentsResponse = {
        experiments: [MOCK_EXPERIMENT],
        total_size: 1,
      };
      return response;
    });
    getPipelineSpy.mockImplementation(() => MOCK_PIPELINE);
    getPipelineVersionSpy.mockImplementation(() => MOCK_PIPELINE_VERSION);
    getRunSpy.mockImplementation(() => MOCK_RUN_DETAIL);
    updateBannerSpy.mockImplementation((opts: any) => {
      if (opts?.mode) {
        pageErrorBanners.push(opts);
      }
    });

    MOCK_EXPERIMENT = newMockExperiment();
    MOCK_PIPELINE = newMockPipeline();
    MOCK_RUN_DETAIL = newMockRunDetail();
    MOCK_RUN_WITH_EMBEDDED_PIPELINE = newMockRunWithEmbeddedPipeline();
  });

  afterEach(async () => {
    // unmount() should be called before resetAllMocks() in case any part of the unmount life cycle
    // depends on mocks/spies
    if (tree) {
      tree.unmount();
      tree = undefined;
    }
    TestNewRun.triggerOverride = null;
    if (!allowPageErrors && pageErrorBanners.length > 0) {
      throw new Error(
        `Unexpected page error banner(s): ${JSON.stringify(pageErrorBanners, null, 2)}`,
      );
    }
  });

  it('renders the new run page', async () => {
    tree = await renderNewRunElement(<TestNewRun {...generateProps()} />);
    await flushPromisesInAct();

    expect(stableMuiSnapshotFragment(tree.getRenderResult().asFragment())).toMatchSnapshot();
  });

  it('does not include any action buttons in the toolbar', async () => {
    const props = generateProps();
    // Clear the experiment ID from the query params, as it used at some point to update the
    // breadcrumb, and we cover that in a later test.
    props.location.search = '';

    tree = await renderNewRunElement(<TestNewRun {...props} />);
    await flushPromisesInAct();

    expect(updateToolbarSpy).toHaveBeenLastCalledWith({
      actions: {},
      breadcrumbs: [{ displayName: 'Experiments', href: RoutePage.EXPERIMENTS }],
      pageTitle: 'Start a run',
    });
  });

  it('clears the banner when refresh is called', async () => {
    tree = await renderNewRunElement(<TestNewRun {...(generateProps() as any)} />);
    await flushPromisesInAct();
    updateBannerSpy.mockClear();
    (tree.instance() as TestNewRun).refresh();
    await flushPromisesInAct();
    expect(updateBannerSpy).toHaveBeenCalledTimes(1);
    expect(updateBannerSpy).toHaveBeenLastCalledWith({});
  });

  it('clears the banner when load is called', async () => {
    tree = await renderNewRunElement(<TestNewRun {...(generateProps() as any)} />);
    await flushPromisesInAct();
    updateBannerSpy.mockClear();
    (tree.instance() as TestNewRun).load();
    await flushPromisesInAct();
    expect(updateBannerSpy).toHaveBeenCalledTimes(1);
    expect(updateBannerSpy).toHaveBeenLastCalledWith({});
  });

  it('allows updating the run name', async () => {
    tree = await renderNewRunElement(<TestNewRun {...(generateProps() as any)} />);
    await flushPromisesInAct();

    await act(async () => {
      (tree!.instance() as TestNewRun).handleChange('runName')({
        target: { value: 'run name' },
      });
    });

    await waitFor(() => {
      expect(tree!.state()).toHaveProperty('runName', 'run name');
    });
  });

  it('reports validation error when missing the run name', async () => {
    const props = generateProps();
    props.location.search = `?${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}&${
      QUERY_PARAMS.pipelineVersionId
    }=${MOCK_PIPELINE.default_version!.id}`;

    tree = await renderNewRunElement(<TestNewRun {...props} />);
    await flushPromisesInAct();

    await act(async () => {
      (tree!.instance() as TestNewRun).handleChange('runName')({ target: { value: '' } });
    });

    await waitFor(() => {
      expect(tree!.state()).toHaveProperty('errorMessage', 'Run name is required');
    });
  });

  it('allows updating the run description', async () => {
    tree = await renderNewRunElement(<TestNewRun {...(generateProps() as any)} />);
    await flushPromisesInAct();

    await act(async () => {
      (tree!.instance() as TestNewRun).handleChange('description')({
        target: { value: 'run description' },
      });
    });

    await waitFor(() => {
      expect(tree!.state()).toHaveProperty('description', 'run description');
    });
  });

  it('changes title and form if the new run will recur, based on the radio buttons', async () => {
    TestNewRun.triggerOverride = FIXED_TRIGGER;
    // Default props do not include isRecurring in query params
    tree = await renderNewRunElement(<TestNewRun {...(generateProps() as any)} />);
    await flushPromisesInAct();

    await updateRecurringRunStateAndFlush(tree.instance() as TestNewRun, true);

    expect(stableMuiSnapshotFragment(tree.getRenderResult().asFragment())).toMatchSnapshot();
  });

  it('changes title and form to default state if the new run is a one-off, based on the radio buttons', async () => {
    // Modify props to set page to recurring run form
    const props = generateProps();
    props.location.search = `?${QUERY_PARAMS.isRecurring}=1`;
    tree = await renderNewRunElement(<TestNewRun {...props} />);
    await flushPromisesInAct();

    await updateRecurringRunStateAndFlush(tree.instance() as TestNewRun, false);

    expect(stableMuiSnapshotFragment(tree.getRenderResult().asFragment())).toMatchSnapshot();
  });

  it('exits to the AllRuns page if there is no associated experiment', async () => {
    const props = generateProps();
    // Clear query params which might otherwise include an experiment ID.
    props.location.search = '';

    tree = await renderNewRunElement(<TestNewRun {...props} />);
    await flushPromisesInAct();
    tree.find('#exitNewRunPageBtn').simulate('click');

    expect(historyPushSpy).toHaveBeenCalledWith(RoutePage.RUNS);
  });

  it('fetches the associated experiment if one is present in the query params', async () => {
    const props = generateProps();
    props.location.search = `?${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}`;

    tree = await renderNewRunElement(<TestNewRun {...props} />);
    await flushPromisesInAct();

    expect(getExperimentSpy).toHaveBeenLastCalledWith(MOCK_EXPERIMENT.id);
  });

  it("updates the run's state with the associated experiment if one is present in the query params", async () => {
    const props = generateProps();
    props.location.search = `?${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}`;

    tree = await renderNewRunElement(<TestNewRun {...props} />);
    await flushPromisesInAct();

    expect(tree.state()).toHaveProperty('experiment', MOCK_EXPERIMENT);
    expect(tree.state()).toHaveProperty('experimentName', MOCK_EXPERIMENT.name);
    expect(stableMuiSnapshotFragment(tree.getRenderResult().asFragment())).toMatchSnapshot();
  });

  it('updates the breadcrumb with the associated experiment if one is present in the query params', async () => {
    const props = generateProps();
    props.location.search = `?${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}`;

    tree = await renderNewRunElement(<TestNewRun {...props} />);
    await flushPromisesInAct();

    expect(updateToolbarSpy).toHaveBeenLastCalledWith({
      actions: {},
      breadcrumbs: [
        { displayName: 'Experiments', href: RoutePage.EXPERIMENTS },
        {
          displayName: MOCK_EXPERIMENT.name,
          href: RoutePage.EXPERIMENT_DETAILS.replace(
            ':' + RouteParams.experimentId,
            MOCK_EXPERIMENT.id!,
          ),
        },
      ],
      pageTitle: 'Start a run',
    });
  });

  it("exits to the associated experiment's details page if one is present in the query params", async () => {
    const props = generateProps();
    props.location.search = `?${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}`;

    tree = await renderNewRunElement(<TestNewRun {...props} />);
    await flushPromisesInAct();
    tree.find('#exitNewRunPageBtn').simulate('click');

    expect(historyPushSpy).toHaveBeenCalledWith(
      RoutePage.EXPERIMENT_DETAILS.replace(':' + RouteParams.experimentId, MOCK_EXPERIMENT.id!),
    );
  });

  it("changes the exit button's text if query params indicate this is the first run of an experiment", async () => {
    const props = generateProps();
    props.location.search =
      `?${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}` +
      `&${QUERY_PARAMS.firstRunInExperiment}=1`;

    tree = await renderNewRunElement(<TestNewRun {...props} />);
    await flushPromisesInAct();

    expect(stableMuiSnapshotFragment(tree.getRenderResult().asFragment())).toMatchSnapshot();
  });

  it('shows a page error if getExperiment fails', async () => {
    muteErrors();

    const props = generateProps();
    props.location.search = `?${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}`;

    vi.spyOn(Apis.experimentServiceApiV2, 'getExperiment').mockImplementation(() => {
      throw new Error('v2 experiment fetch failed');
    });

    TestUtils.makeErrorResponseOnce(getExperimentSpy, 'test error message');

    tree = await renderNewRunElement(<TestNewRun {...props} />);
    await flushPromisesInAct();

    await waitFor(() =>
      expect(updateBannerSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          additionalInfo: 'test error message',
          message: `Error: failed to retrieve associated experiment: ${MOCK_EXPERIMENT.id}. Click Details for more information.`,
          mode: 'error',
        }),
      ),
    );
  });

  it('fetches the associated pipeline if one is present in the query params', async () => {
    const randomSpy = vi.spyOn(Math, 'random');
    randomSpy.mockImplementation(() => 0.5);

    const props = generateProps();
    props.location.search = `?${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}&${
      QUERY_PARAMS.pipelineVersionId
    }=${MOCK_PIPELINE.default_version!.id}`;

    tree = await renderNewRunElement(<TestNewRun {...props} />);
    await flushPromisesInAct();

    expect(tree.state()).toHaveProperty('pipeline', MOCK_PIPELINE);
    expect(tree.state()).toHaveProperty('pipelineName', MOCK_PIPELINE.name);
    expect(tree.state()).toHaveProperty('pipelineVersion', MOCK_PIPELINE_VERSION);
    expect((tree.state() as any).runName).toMatch(/Run of original mock pipeline version name/);
    expect(screen.getByDisplayValue(MOCK_PIPELINE.name)).toBeInTheDocument();
    expect(screen.getByDisplayValue(MOCK_PIPELINE_VERSION.name!)).toBeInTheDocument();

    randomSpy.mockRestore();
  });

  it('shows a page error if getPipeline fails', async () => {
    muteErrors();

    const props = generateProps();
    props.location.search = `?${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}`;

    TestUtils.makeErrorResponseOnce(getPipelineSpy, 'test error message');

    tree = await renderNewRunElement(<TestNewRun {...props} />);
    await flushPromisesInAct();

    expect(updateBannerSpy).toHaveBeenLastCalledWith(
      expect.objectContaining({
        additionalInfo: 'test error message',
        message: `Error: failed to retrieve pipeline: ${MOCK_PIPELINE.id}. Click Details for more information.`,
        mode: 'error',
      }),
    );
  });

  it('shows a page error if getPipelineVersion fails', async () => {
    muteErrors();

    const props = generateProps();
    props.location.search = `?${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}&${QUERY_PARAMS.pipelineVersionId}=${MOCK_PIPELINE_VERSION.id}`;

    TestUtils.makeErrorResponseOnce(getPipelineVersionSpy, 'test error message');

    tree = await renderNewRunElement(<TestNewRun {...props} />);
    await flushPromisesInAct();

    expect(updateBannerSpy).toHaveBeenLastCalledWith(
      expect.objectContaining({
        additionalInfo: 'test error message',
        message: `Error: failed to retrieve pipeline version: ${MOCK_PIPELINE_VERSION.id}. Click Details for more information.`,
        mode: 'error',
      }),
    );
  });

  it('renders a warning message if there are pipeline parameters with empty values', async () => {
    tree = await renderNewRunElement(<TestNewRun {...(generateProps() as any)} />);
    await flushPromisesInAct();

    const pipeline = newMockPipelineWithParameters();
    await setStateAndFlush(tree, { parameters: pipeline.parameters });

    // Ensure that at least one of the provided parameters has a missing value.
    expect((pipeline.parameters || []).some((parameter) => !parameter.value)).toBe(true);
    expect(tree.find('#missing-parameters-message').exists()).toBe(true);
  });

  it('does not render a warning message if there are no pipeline parameters with empty values', async () => {
    tree = await renderNewRunElement(<TestNewRun {...(generateProps() as any)} />);
    await flushPromisesInAct();

    const pipeline = newMockPipelineWithParameters();
    (pipeline.parameters || []).forEach((parameter) => {
      parameter.value = 'I am not set';
    });
    await setStateAndFlush(tree, { parameters: pipeline.parameters });

    // Ensure all provided parameters have valid values.
    expect((pipeline.parameters || []).every((parameter) => !!parameter.value)).toBe(true);
    expect(tree.find('#missing-parameters-message').exists()).toBe(false);
  });

  describe('choosing a pipeline', () => {
    it("opens up the pipeline selector modal when users clicks 'Choose'", async () => {
      tree = await renderNewRunElement(<TestNewRun {...(generateProps() as any)} />);
      await flushPromisesInAct();

      await simulateAndFlush(tree.find('#choosePipelineBtn').at(0), 'click');
      expect(tree.state('pipelineSelectorOpen')).toBe(true);
    }, 20000);

    it('closes the pipeline selector modal', async () => {
      tree = await renderNewRunElement(<TestNewRun {...(generateProps() as any)} />);
      await flushPromisesInAct();

      await simulateAndFlush(tree.find('#choosePipelineBtn').at(0), 'click');
      expect(tree.state('pipelineSelectorOpen')).toBe(true);

      await simulateAndFlush(tree.find('#cancelPipelineSelectionBtn').at(0), 'click');
      expect(tree.state('pipelineSelectorOpen')).toBe(false);
    });

    it('sets the pipeline from the selector modal when confirmed', async () => {
      tree = await renderNewRunElement(
        <TestNewRun
          {...generateProps()}
          namespace=''
          existingPipelineId=''
          handlePipelineIdChange={vi.fn()}
          existingPipelineVersionId=''
          handlePipelineVersionIdChange={vi.fn()}
        />,
        { wrapInCommonWrapper: true },
      );

      const oldPipeline = newMockPipeline();
      const newPipeline = newMockPipeline();
      const newPipelineVersion = newMockPipelineVersion();
      newPipeline.default_version = newPipelineVersion;

      newPipeline.id = 'new-pipeline-id';
      newPipeline.display_name = newPipeline.name = 'new-pipeline';
      newPipelineVersion.id = 'new-pipeline-version-id';
      newPipelineVersion.display_name = newPipelineVersion.name = 'new-pipeline-params';

      const listPipelineSpy = vi.spyOn(Apis.pipelineServiceApi, 'listPipelines');
      listPipelineSpy.mockImplementation(() => {
        const response: ApiListPipelinesResponse = {
          pipelines: [oldPipeline, newPipeline],
          total_size: 2,
        };
        return response;
      });

      const choosePipelineButton = screen.getAllByText('Choose')[0];
      fireEvent.click(choosePipelineButton);

      getPipelineSpy.mockImplementationOnce(() => newPipeline);
      getPipelineVersionSpy.mockImplementation(() => newPipelineVersion);

      const expectedPipeline = await screen.findByText(newPipeline.name);
      fireEvent.click(expectedPipeline);

      await waitFor(() => {
        expect(getPipelineSpy).toHaveBeenCalled();
      });

      const usePipelineButton = screen.getByText('Use this pipeline');
      fireEvent.click(usePipelineButton);

      await screen.findByDisplayValue(newPipeline.name);
      await screen.findByDisplayValue(newPipelineVersion.name);
      await screen.findByDisplayValue((content, _) =>
        content.startsWith(`Run of ${newPipelineVersion.name}`),
      );
    });

    it('enables choose button for pipeline version after pipeline is uploaded from selector', async () => {
      const uploadPipelineSpy = vi
        .spyOn(Apis, 'uploadPipeline')
        .mockImplementation(() => MOCK_PIPELINE);
      tree = await renderNewRunElement(<TestNewRun {...(generateProps() as any)} />);

      const chooseVersionBtn = screen.getByRole('button', {
        name: 'Choose pipeline version',
      }) as HTMLButtonElement;
      // Choose button is disabled in the beginning
      expect(chooseVersionBtn.disabled).toEqual(true);

      const choosePipelineBtn = screen.getByRole('button', { name: 'Choose pipeline' });
      await clickAndFlush(choosePipelineBtn); // Open pipeline selector

      const uploadPipelineBtn = screen.getByText('Upload pipeline');
      await clickAndFlush(uploadPipelineBtn); // Open upload pipeline dialog

      // mock drop file from local.
      const dropZone = screen.getByTestId('upload-pipeline-dropzone');
      const file = new File(['file contents'], 'test-pipeline.yaml', { type: 'text/yaml' });
      await invokeAndFlush(() => {
        fireEvent.drop(dropZone, {
          dataTransfer: dataTransferWithFiles(file),
        });
      });

      const uploadBtn = await screen.findByText('Upload');
      expect(uploadBtn.closest('button')?.disabled).toEqual(false);
      await clickAndFlush(uploadBtn as HTMLElement);

      await waitFor(() => {
        expect(uploadPipelineSpy).toHaveBeenCalled();
      });

      expect(chooseVersionBtn.disabled).toEqual(false);
    });

    it('does not set the pipeline from the selector modal when cancelled', async () => {
      tree = await renderNewRunElement(<TestNewRun {...(generateProps() as any)} />);
      await flushPromisesInAct();

      const oldPipeline = newMockPipeline();
      oldPipeline.id = 'old-pipeline-id';
      oldPipeline.name = 'old-pipeline-name';
      const newPipeline = newMockPipeline();
      newPipeline.id = 'new-pipeline-id';
      newPipeline.name = 'new-pipeline-name';
      getPipelineSpy.mockImplementation(() => newPipeline);
      tree.setState({ pipeline: oldPipeline, pipelineName: oldPipeline.name });

      tree.find('#choosePipelineBtn').at(0).simulate('click');
      expect(tree.state('pipelineSelectorOpen')).toBe(true);

      // Simulate selecting pipeline
      tree.setState({ unconfirmedSelectedPipeline: newPipeline });

      // Cancel pipeline selector
      tree.find('#cancelPipelineSelectionBtn').at(0).simulate('click');
      expect(tree.state('pipelineSelectorOpen')).toBe(false);

      expect(tree.state('pipeline')).toEqual(oldPipeline);
      expect(tree.state('pipelineName')).toEqual(oldPipeline.name);
      expect(tree.state('pipelineSelectorOpen')).toBe(false);
      await flushPromisesInAct();
    });

    it('enables choose button for pipeline version after clicking cancel in selector', async () => {
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}&${
        QUERY_PARAMS.pipelineVersionId
      }=${MOCK_PIPELINE.default_version!.id}`;
      tree = await renderNewRunElement(<TestNewRun {...props} />);

      await waitFor(() => {
        expect(getPipelineSpy).toHaveBeenCalled();
      });

      const chooseVersionBtn = screen.getAllByText('Choose')[1];
      // Choose button is enabled in the beginning
      expect(chooseVersionBtn.closest('button')?.disabled).toEqual(false);

      const choosePipelineBtn = screen.getAllByText('Choose')[0];
      await clickAndFlush(choosePipelineBtn); // Open pipeline selector

      const cancelBtn = screen.getAllByText('Cancel')[0];
      await clickAndFlush(cancelBtn as HTMLElement);

      // Choose button is still enabled after clicking Cancel in selector
      expect(chooseVersionBtn.closest('button')?.disabled).toEqual(false);
    });
  });

  describe('choosing a pipeline version', () => {
    it('disable choose (version) button if pipeline is empty', async () => {
      tree = await renderNewRunElement(
        <TestNewRun
          {...generateProps()}
          namespace=''
          existingPipelineId=''
          handlePipelineIdChange={vi.fn()}
          existingPipelineVersionId=''
          handlePipelineVersionIdChange={vi.fn()}
        />,
        { wrapInCommonWrapper: true },
      );

      const choosePipelineVersionButton = screen.getAllByText('Choose')[1];
      expect(choosePipelineVersionButton.closest('button')?.disabled).toEqual(true);
    });

    it('sets the pipeline version from the selector modal when confirmed', async () => {
      tree = await renderNewRunElement(
        <TestNewRun
          {...generateProps()}
          namespace=''
          existingPipelineId=''
          handlePipelineIdChange={vi.fn()}
          existingPipelineVersionId=''
          handlePipelineVersionIdChange={vi.fn()}
        />,
        { wrapInCommonWrapper: true },
      );

      const newPipeline = newMockPipeline();
      newPipeline.id = 'new-pipeline-id';
      newPipeline.display_name = newPipeline.name = 'new-pipeline';

      const listPipelineSpy = vi.spyOn(Apis.pipelineServiceApi, 'listPipelines');
      listPipelineSpy.mockImplementation(() => {
        const response: ApiListPipelinesResponse = {
          pipelines: [newPipeline],
          total_size: 1,
        };
        return response;
      });

      const oldPipelineVersion = newMockPipelineVersion();
      oldPipelineVersion.id = 'pipeline-version-id';
      oldPipelineVersion.display_name = oldPipelineVersion.name = 'pipeline-version';

      const latestPipelineVersion = newMockPipelineVersion();
      latestPipelineVersion.id = 'latest-pipeline-version-id';
      latestPipelineVersion.display_name = latestPipelineVersion.name = 'latest-pipeline-version';

      const listPipelineVersionSpy = vi.spyOn(Apis.pipelineServiceApi, 'listPipelineVersions');
      listPipelineVersionSpy.mockImplementation(() => {
        const response: ApiListPipelineVersionsResponse = {
          versions: [oldPipelineVersion, latestPipelineVersion],
          total_size: 2,
        };
        return response;
      });

      // Choose pipeline first
      const choosePipelineButton = screen.getAllByText('Choose')[0];
      fireEvent.click(choosePipelineButton);

      getPipelineSpy.mockImplementationOnce(() => newPipeline);

      const expectedPipeline = await screen.findByText(newPipeline.name);
      fireEvent.click(expectedPipeline);

      await waitFor(() => {
        expect(getPipelineSpy).toHaveBeenCalled();
      });

      const usePipelineButton = screen.getByText('Use this pipeline');
      fireEvent.click(usePipelineButton);

      // And then choose the version
      const choosePipelineVersionButton = screen.getAllByText('Choose')[1];
      await waitFor(() => {
        expect(choosePipelineVersionButton.closest('button')?.disabled).toEqual(false);
      });
      fireEvent.click(choosePipelineVersionButton);

      // Wait for the modal to open and pipeline versions to load
      await waitFor(() => {
        expect(listPipelineVersionSpy).toHaveBeenCalled();
      });

      getPipelineVersionSpy.mockImplementation(() => latestPipelineVersion);

      // Find and click the pipeline version in the modal
      const expectedPipelineVersion = await screen.findByText(latestPipelineVersion.name);
      fireEvent.click(expectedPipelineVersion);

      await waitFor(() => {
        expect(getPipelineVersionSpy).toHaveBeenCalled();
      });

      const usePipelineVersionBtn = screen.getByText('Use this pipeline version');
      fireEvent.click(usePipelineVersionBtn);

      // Verify the selected pipeline version is displayed
      await screen.findByDisplayValue(latestPipelineVersion.name);
      await screen.findByDisplayValue((content, _) =>
        content.startsWith(`Run of ${latestPipelineVersion.name}`),
      );
    });
  });

  describe('choosing an experiment', () => {
    it("opens up the experiment selector modal when users clicks 'Choose'", async () => {
      tree = await renderNewRunElement(<TestNewRun {...(generateProps() as any)} />);
      await flushPromisesInAct();

      await simulateAndFlush(tree.find('#chooseExperimentBtn').at(0), 'click');
      expect(tree.state('experimentSelectorOpen')).toBe(true);
      expect(listExperimentsSpy).toHaveBeenCalledWith(
        '',
        10,
        'created_at desc',
        encodeURIComponent(
          JSON.stringify({
            predicates: [
              {
                key: 'storage_state',
                op: PredicateOp.NOT_EQUALS,
                string_value: ApiExperimentStorageState.STORAGESTATE_ARCHIVED.toString(),
              },
            ],
          } as ApiFilter),
        ),
        undefined,
        undefined,
      );
    });

    it('lists available experiments by namespace if available', async () => {
      tree = await renderNewRunElement(
        <TestNewRun {...(generateProps() as any)} namespace='test-ns' />,
      );
      await flushPromisesInAct();

      await simulateAndFlush(tree.find('#chooseExperimentBtn').at(0), 'click');
      expect(listExperimentsSpy).toHaveBeenCalledWith(
        '',
        10,
        'created_at desc',
        encodeURIComponent(
          JSON.stringify({
            predicates: [
              {
                key: 'storage_state',
                op: PredicateOp.NOT_EQUALS,
                string_value: ApiExperimentStorageState.STORAGESTATE_ARCHIVED.toString(),
              },
            ],
          } as ApiFilter),
        ),
        'NAMESPACE',
        'test-ns',
      );
    });

    it('closes the experiment selector modal', async () => {
      tree = await renderNewRunElement(<TestNewRun {...(generateProps() as any)} />);
      await flushPromisesInAct();

      await simulateAndFlush(tree.find('#chooseExperimentBtn').at(0), 'click');
      expect(tree.state('experimentSelectorOpen')).toBe(true);

      await simulateAndFlush(tree.find('#cancelExperimentSelectionBtn').at(0), 'click');
      expect(tree.state('experimentSelectorOpen')).toBe(false);
    });

    it('sets the experiment from the selector modal when confirmed', async () => {
      tree = await renderNewRunElement(<TestNewRun {...(generateProps() as any)} />);
      await flushPromisesInAct();

      const oldExperiment = newMockExperiment();
      oldExperiment.id = 'old-experiment-id';
      oldExperiment.name = 'old-experiment-name';
      const newExperiment = newMockExperiment();
      newExperiment.id = 'new-experiment-id';
      newExperiment.name = 'new-experiment-name';
      getExperimentSpy.mockImplementation(() => newExperiment);
      tree.setState({ experiment: oldExperiment, experimentName: oldExperiment.name });

      tree.find('#chooseExperimentBtn').at(0).simulate('click');
      expect(tree.state('experimentSelectorOpen')).toBe(true);

      // Simulate selecting experiment
      tree.setState({ unconfirmedSelectedExperiment: newExperiment });

      // Confirm experiment selector
      tree.find('#useExperimentBtn').at(0).simulate('click');
      await flushPromisesInAct();
      expect(tree.state('experimentSelectorOpen')).toBe(false);

      expect(tree.state('experiment')).toEqual(newExperiment);
      expect(tree.state('experimentName')).toEqual(newExperiment.name);
      expect(tree.state('experimentSelectorOpen')).toBe(false);
      await flushPromisesInAct();
    });

    it('does not set the experiment from the selector modal when cancelled', async () => {
      tree = await renderNewRunElement(<TestNewRun {...(generateProps() as any)} />);
      await flushPromisesInAct();

      const oldExperiment = newMockExperiment();
      oldExperiment.id = 'old-experiment-id';
      oldExperiment.name = 'old-experiment-name';
      const newExperiment = newMockExperiment();
      newExperiment.id = 'new-experiment-id';
      newExperiment.name = 'new-experiment-name';
      getExperimentSpy.mockImplementation(() => newExperiment);
      tree.setState({ experiment: oldExperiment, experimentName: oldExperiment.name });

      tree.find('#chooseExperimentBtn').at(0).simulate('click');
      expect(tree.state('experimentSelectorOpen')).toBe(true);

      // Simulate selecting experiment
      tree.setState({ unconfirmedSelectedExperiment: newExperiment });

      // Cancel experiment selector
      tree.find('#cancelExperimentSelectionBtn').at(0).simulate('click');
      expect(tree.state('experimentSelectorOpen')).toBe(false);

      expect(tree.state('experiment')).toEqual(oldExperiment);
      expect(tree.state('experimentName')).toEqual(oldExperiment.name);
      expect(tree.state('experimentSelectorOpen')).toBe(false);
      await flushPromisesInAct();
    });
  });

  // TODO: Add test for when dialog is dismissed. Due to the particulars of how the Dialog element
  // works, this will not be possible until it's wrapped in some manner, like UploadPipelineDialog
  // in PipelineList

  describe('cloning from a run', () => {
    it('fetches the original run if an ID is present in the query params', async () => {
      const run = newMockRunDetail().run!;
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.cloneFromRun}=${run.id}`;

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(getRunSpy).toHaveBeenLastCalledWith(run.id);
    });

    it("automatically generates the new run name based on the original run's name", async () => {
      const runDetail = newMockRunDetail();
      runDetail.run!.name = '-original run-';
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.cloneFromRun}=${runDetail.run!.id}`;

      getRunSpy.mockImplementation(() => runDetail);

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(tree.state('runName')).toBe('Clone of -original run-');
    });

    it('automatically generates the new clone name if the original run was a clone', async () => {
      const runDetail = newMockRunDetail();
      runDetail.run!.name = 'Clone of some run';
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.cloneFromRun}=${runDetail.run!.id}`;

      getRunSpy.mockImplementation(() => runDetail);

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(tree.state('runName')).toBe('Clone (2) of some run');
    });

    it('uses service account in the original run', async () => {
      const defaultRunDetail = newMockRunDetail();
      const runDetail = {
        ...defaultRunDetail,
        run: {
          ...defaultRunDetail.run,
          service_account: 'sa1',
        },
      };
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.cloneFromRun}=${runDetail.run!.id}`;
      getRunSpy.mockImplementation(() => runDetail);

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(tree.state('serviceAccount')).toBe('sa1');
    });

    it('uses the query param experiment ID over the one in the original run if an ID is present in both', async () => {
      const experiment = newMockExperiment();
      const runDetail = newMockRunDetail();
      runDetail.run!.resource_references = [
        {
          key: { id: `${experiment.id}-different`, type: ApiResourceType.EXPERIMENT },
        },
      ];
      const props = generateProps();
      props.location.search =
        `?${QUERY_PARAMS.cloneFromRun}=${runDetail.run!.id}` +
        `&${QUERY_PARAMS.experimentId}=${experiment.id}`;

      getRunSpy.mockImplementation(() => runDetail);

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(getRunSpy).toHaveBeenLastCalledWith(runDetail.run!.id);
      expect(getExperimentSpy).toHaveBeenLastCalledWith(experiment.id);
    });

    it('uses the experiment ID in the original run if no experiment ID is present in query params', async () => {
      const originalRunExperimentId = 'original-run-experiment-id';
      const runDetail = newMockRunDetail();
      runDetail.run!.resource_references = [
        {
          key: { id: originalRunExperimentId, type: ApiResourceType.EXPERIMENT },
        },
      ];
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.cloneFromRun}=${runDetail.run!.id}`;

      getRunSpy.mockImplementation(() => runDetail);

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(getRunSpy).toHaveBeenLastCalledWith(runDetail.run!.id);
      expect(getExperimentSpy).toHaveBeenLastCalledWith(originalRunExperimentId);
    });

    it('retrieves the pipeline from the original run, even if there is a pipeline ID in the query params', async () => {
      // The error is caused by incomplete mock data.
      muteErrors();

      const runDetail = newMockRunDetail();
      runDetail.run!.pipeline_spec = { pipeline_id: 'original-run-pipeline-id' };
      const props = generateProps();
      props.location.search =
        `?${QUERY_PARAMS.cloneFromRun}=${runDetail.run!.id}` +
        `&${QUERY_PARAMS.pipelineId}=some-other-pipeline-id`;

      getRunSpy.mockImplementation(() => runDetail);

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(getPipelineSpy).toHaveBeenLastCalledWith(runDetail.run!.pipeline_spec!.pipeline_id);
    });

    it('shows a page error if getPipeline fails to find the pipeline from the original run', async () => {
      muteErrors();

      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.cloneFromRun}=${MOCK_RUN_DETAIL.run!.id}`;

      TestUtils.makeErrorResponseOnce(getPipelineSpy, 'test error message');

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(updateBannerSpy).toHaveBeenLastCalledWith(
        expect.objectContaining({
          additionalInfo: 'test error message',
          message:
            'Error: failed to find a pipeline corresponding to that of the original run:' +
            ` ${MOCK_RUN_DETAIL.run!.id}. Click Details for more information.`,
          mode: 'error',
        }),
      );
    });

    it('shows an error if getPipeline fails to find the pipeline from the original run', async () => {
      muteErrors();

      const runDetail = newMockRunDetail();
      runDetail.run!.pipeline_spec!.pipeline_id = undefined;
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.cloneFromRun}=${runDetail.run!.id}`;

      getRunSpy.mockImplementation(() => runDetail);

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(updateBannerSpy).toHaveBeenLastCalledWith(
        expect.objectContaining({
          message:
            "Error: failed to read the clone run's pipeline definition. Click Details for more information.",
          mode: 'error',
        }),
      );
    });

    it('does not call getPipeline if original run has pipeline spec instead of id', async () => {
      // Error expected because of incompelte mock data.
      muteErrors();

      const runDetail = newMockRunDetail();
      delete runDetail.run!.pipeline_spec!.pipeline_id;
      runDetail.run!.pipeline_spec!.workflow_manifest = 'test workflow yaml';
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.cloneFromRun}=${runDetail.run!.id}`;

      getRunSpy.mockImplementation(() => runDetail);

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(getPipelineSpy).not.toHaveBeenCalled();
    });

    it('shows a page error if parsing embedded pipeline yaml fails', async () => {
      muteErrors();

      const runDetail = newMockRunDetail();
      delete runDetail.run!.pipeline_spec!.pipeline_id;
      runDetail.run!.pipeline_spec!.workflow_manifest = '!definitely not yaml';
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.cloneFromRun}=${runDetail.run!.id}`;

      getRunSpy.mockImplementation(() => runDetail);

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(updateBannerSpy).toHaveBeenLastCalledWith(
        expect.objectContaining({
          message:
            "Error: failed to read the clone run's pipeline definition. Click Details for more information.",
          mode: 'error',
        }),
      );
    });

    it('loads and selects embedded pipeline from run', async () => {
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.cloneFromRun}=${
        MOCK_RUN_WITH_EMBEDDED_PIPELINE.run!.id
      }`;

      getRunSpy.mockImplementation(() => MOCK_RUN_WITH_EMBEDDED_PIPELINE);

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(tree.state('workflowFromRun')).toEqual({
        metadata: { name: 'embedded' },
        parameters: [],
      });
      expect(tree.state('useWorkflowFromRun')).toBe(true);
    });

    it("shows a page error if the original run's workflow_manifest is undefined", async () => {
      muteErrors();

      const runDetail = newMockRunDetail();
      runDetail.run!.pipeline_spec!.workflow_manifest = undefined;
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.cloneFromRun}=${runDetail.run!.id}`;

      getRunSpy.mockImplementation(() => runDetail);

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(updateBannerSpy).toHaveBeenLastCalledWith(
        expect.objectContaining({
          message: `Error: run ${runDetail.run!.id} had no workflow manifest`,
          mode: 'error',
        }),
      );
    });

    it("shows a page error if the original run's workflow_manifest is invalid JSON", async () => {
      muteErrors();

      const runDetail = newMockRunWithEmbeddedPipeline();
      runDetail.run!.pipeline_spec!.workflow_manifest = 'not json';
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.cloneFromRun}=${runDetail.run!.id}`;

      getRunSpy.mockImplementation(() => runDetail);

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(updateBannerSpy).toHaveBeenLastCalledWith(
        expect.objectContaining({
          message:
            "Error: failed to read the clone run's pipeline definition. Click Details for more information.",
          mode: 'error',
        }),
      );
    });

    it("gets the pipeline parameter values of the original run's pipeline", async () => {
      const runDetail = newMockRunDetail();
      const originalRunPipelineParams: ApiParameter[] = [
        { name: 'thisTestParam', value: 'thisTestVal' },
      ];
      runDetail.pipeline_runtime!.workflow_manifest = JSON.stringify({
        spec: {
          arguments: {
            parameters: originalRunPipelineParams,
          },
        },
      });
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.cloneFromRun}=${runDetail.run!.id}`;

      getRunSpy.mockImplementation(() => runDetail);

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(tree.state('parameters')).toEqual(originalRunPipelineParams);
    });

    it('shows a page error if getRun fails', async () => {
      muteErrors();

      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.cloneFromRun}=${MOCK_RUN_DETAIL.run!.id}`;

      TestUtils.makeErrorResponseOnce(getRunSpy, 'test error message');

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(updateBannerSpy).toHaveBeenLastCalledWith(
        expect.objectContaining({
          additionalInfo: 'test error message',
          message: `Error: failed to retrieve original run: ${
            MOCK_RUN_DETAIL.run!.id
          }. Click Details for more information.`,
          mode: 'error',
        }),
      );
    });
  });

  // TODO: test other attributes and scenarios
  describe('cloning from a recurring run', () => {
    it('clones trigger schedule', async () => {
      const jobDetail = newMockJob();
      const startTime = new Date(1234);
      jobDetail.name = 'job1';
      jobDetail.trigger = {
        periodic_schedule: {
          interval_second: '360',
          start_time: startTime.toISOString() as any,
        },
      };
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.cloneFromRecurringRun}=${jobDetail.id}`;

      getJobSpy.mockImplementation(() => jobDetail);

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(tree.state('runName')).toBe('Clone of job1');
      expect(tree.state('trigger')).toEqual({
        periodic_schedule: {
          interval_second: '360',
          start_time: '1970-01-01T00:00:01.234Z',
        },
      });
    });
  });

  describe('arriving from pipeline details page', () => {
    let mockEmbeddedPipelineProps: PageProps;
    beforeEach(() => {
      mockEmbeddedPipelineProps = generateProps();
      mockEmbeddedPipelineProps.location.search = `?${QUERY_PARAMS.fromRunId}=${
        MOCK_RUN_WITH_EMBEDDED_PIPELINE.run!.id
      }`;
      getRunSpy.mockImplementation(() => MOCK_RUN_WITH_EMBEDDED_PIPELINE);
    });

    it('indicates that a pipeline is preselected and provides a means of selecting a different pipeline', async () => {
      tree = await renderNewRunElement(<TestNewRun {...(mockEmbeddedPipelineProps as any)} />);
      await flushPromisesInAct();

      expect(tree.state('useWorkflowFromRun')).toBe(true);
      expect(tree.state('usePipelineFromRunLabel')).toBe('Using pipeline from previous page.');
      expect(stableMuiSnapshotFragment(tree.getRenderResult().asFragment())).toMatchSnapshot();
    });

    it('retrieves the run with the embedded pipeline', async () => {
      tree = await renderNewRunElement(<TestNewRun {...(mockEmbeddedPipelineProps as any)} />);
      await flushPromisesInAct();

      expect(getRunSpy).toHaveBeenLastCalledWith(MOCK_RUN_WITH_EMBEDDED_PIPELINE.run!.id);
    });

    it('parses the embedded workflow and stores it in state', async () => {
      MOCK_RUN_WITH_EMBEDDED_PIPELINE.run!.pipeline_spec!.workflow_manifest =
        JSON.stringify(MOCK_PIPELINE);

      tree = await renderNewRunElement(<TestNewRun {...(mockEmbeddedPipelineProps as any)} />);
      await flushPromisesInAct();

      expect(tree.state('workflowFromRun')).toEqual(MOCK_PIPELINE);
      expect(tree.state('parameters')).toEqual(MOCK_PIPELINE.parameters);
      expect(tree.state('useWorkflowFromRun')).toBe(true);
    });

    it('displays a page error if it fails to parse the embedded pipeline', async () => {
      muteErrors();

      MOCK_RUN_WITH_EMBEDDED_PIPELINE.run!.pipeline_spec!.workflow_manifest = 'not JSON';

      tree = await renderNewRunElement(<TestNewRun {...(mockEmbeddedPipelineProps as any)} />);
      await flushPromisesInAct();

      expect(updateBannerSpy).toHaveBeenLastCalledWith(
        expect.objectContaining({
          additionalInfo: 'Unexpected token \'o\', "not JSON" is not valid JSON',
          message:
            "Error: failed to parse the embedded pipeline's spec: not JSON. Click Details for more information.",
          mode: 'error',
        }),
      );
    });

    it('displays a page error if referenced run has no embedded pipeline', async () => {
      muteErrors();

      // Remove workflow_manifest entirely
      delete MOCK_RUN_WITH_EMBEDDED_PIPELINE.run!.pipeline_spec!.workflow_manifest;

      tree = await renderNewRunElement(<TestNewRun {...(mockEmbeddedPipelineProps as any)} />);
      await flushPromisesInAct();

      expect(updateBannerSpy).toHaveBeenLastCalledWith(
        expect.objectContaining({
          message: `Error: somehow the run provided in the query params: ${
            MOCK_RUN_WITH_EMBEDDED_PIPELINE.run!.id
          } had no embedded pipeline.`,
          mode: 'error',
        }),
      );
    });

    it('displays a page error if it fails to retrieve the run containing the embedded pipeline', async () => {
      muteErrors();

      getRunSpy.mockReset();
      TestUtils.makeErrorResponse(getRunSpy, 'test - error!');

      tree = await renderNewRunElement(<TestNewRun {...(mockEmbeddedPipelineProps as any)} />);
      await flushPromisesInAct();

      expect(updateBannerSpy).toHaveBeenLastCalledWith(
        expect.objectContaining({
          additionalInfo: 'test - error!',
          message: `Error: failed to retrieve the specified run: ${
            MOCK_RUN_WITH_EMBEDDED_PIPELINE.run!.id
          }. Click Details for more information.`,
          mode: 'error',
        }),
      );
    });
  });

  describe('starting a new run', () => {
    it("disables 'Start' new run button by default", async () => {
      tree = await renderNewRunElement(<TestNewRun {...(generateProps() as any)} />);
      await flushPromisesInAct();

      expect(tree.find('#startNewRunBtn').props()).toHaveProperty('disabled', true);
    });

    it("enables the 'Start' new run button if pipeline ID and pipeline version ID in query params and run name entered", async () => {
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}&${QUERY_PARAMS.pipelineVersionId}=${MOCK_PIPELINE_VERSION.id}`;

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await updateFieldAndFlush(tree.instance() as TestNewRun, 'runName', 'run name');

      expect(tree.find('#startNewRunBtn').props()).toHaveProperty('disabled', false);
    });

    it("re-disables the 'Start' new run button if pipeline ID and pipeline version ID in query params and run name entered then cleared", async () => {
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}&${QUERY_PARAMS.pipelineVersionId}=${MOCK_PIPELINE_VERSION.id}`;

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await act(async () => {
        (tree!.instance() as TestNewRun).handleChange('runName')({
          target: { value: 'run name' },
        });
      });
      await waitFor(() => {
        expect(tree!.find('#startNewRunBtn').props()).toHaveProperty('disabled', false);
      });

      await act(async () => {
        (tree!.instance() as TestNewRun).handleChange('runName')({ target: { value: '' } });
      });
      await waitFor(() => {
        expect(tree!.find('#startNewRunBtn').props()).toHaveProperty('disabled', true);
      });
    });

    it("sends a request to Start a run when 'Start' is clicked", async () => {
      const props = generateProps();
      props.location.search =
        `?${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}` +
        `&${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}` +
        `&${QUERY_PARAMS.pipelineVersionId}=${MOCK_PIPELINE_VERSION.id}`;

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      await updateFieldAndFlush(tree.instance() as TestNewRun, 'runName', 'test run name');
      await updateFieldAndFlush(
        tree.instance() as TestNewRun,
        'description',
        'test run description',
      );
      await updateFieldAndFlush(
        tree.instance() as TestNewRun,
        'serviceAccount',
        'service-account-name',
      );

      await simulateAndFlush(tree.find('#startNewRunBtn').hostNodes(), 'click');
      // The start APIs are called in a callback triggered by clicking 'Start', so we wait again
      await flushPromisesInAct();

      expect(startRunSpy).toHaveBeenCalledTimes(1);
      expect(startRunSpy).toHaveBeenLastCalledWith({
        description: 'test run description',
        name: 'test run name',
        pipeline_spec: {
          parameters: MOCK_PIPELINE.parameters,
        },
        service_account: 'service-account-name',
        resource_references: [
          {
            key: {
              id: MOCK_EXPERIMENT.id,
              type: ApiResourceType.EXPERIMENT,
            },
            relationship: ApiRelationship.OWNER,
          },
          {
            key: {
              id: MOCK_PIPELINE_VERSION.id,
              type: ApiResourceType.PIPELINE_VERSION,
            },
            relationship: ApiRelationship.CREATOR,
          },
        ],
      });
    });

    it('sends a request to Start a run with the json editor open', async () => {
      const props = generateProps();
      const pipeline = newMockPipelineWithParameters();
      pipeline.parameters = [{ name: 'testName', value: 'testValue' }];
      props.location.search =
        `?${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}` +
        `&${QUERY_PARAMS.pipelineId}=${pipeline.id}`;
      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      await setStateAndFlush(tree, { parameters: pipeline.parameters });
      await updateFieldAndFlush(tree.instance() as TestNewRun, 'runName', 'test run name');
      await updateFieldAndFlush(
        tree.instance() as TestNewRun,
        'description',
        'test run description',
      );

      await simulateAndFlush(tree.find('input#newRunPipelineParam0'), 'change', {
        target: { value: '{"test2": "value2"}' },
      });

      await clickAndFlush(screen.getByRole('button', { name: 'Open Json Editor' }));

      await simulateAndFlush(tree.find('BusyButton#startNewRunBtn'), 'click');
      // The start APIs are called in a callback triggered by clicking 'Start', so we wait again
      await flushPromisesInAct();

      expect(startRunSpy).toHaveBeenCalledTimes(1);
      expect(startRunSpy).toHaveBeenLastCalledWith({
        description: 'test run description',
        name: 'test run name',
        pipeline_spec: {
          parameters: [{ name: 'testName', value: '{\n  "test2": "value2"\n}' }],
        },
        service_account: '',
        resource_references: [
          {
            key: {
              id: MOCK_EXPERIMENT.id,
              type: ApiResourceType.EXPERIMENT,
            },
            relationship: ApiRelationship.OWNER,
          },
          {
            key: {
              id: 'original-run-pipeline-version-id',
              type: ApiResourceType.PIPELINE_VERSION,
            },
            relationship: ApiRelationship.CREATOR,
          },
        ],
      });
    });

    it('updates the parameters in state on handleParamChange', async () => {
      const props = generateProps();
      const pipeline = newMockPipeline();
      const pipelineVersion = newMockPipelineVersion();
      pipelineVersion.parameters = [
        { name: 'param-1', value: '' },
        { name: 'param-2', value: 'prefilled value' },
      ];
      props.location.search = `?${QUERY_PARAMS.pipelineId}=${pipeline.id}&${QUERY_PARAMS.pipelineVersionId}=${pipelineVersion.id}`;

      getPipelineSpy.mockImplementation(() => pipeline);
      getPipelineVersionSpy.mockImplementation(() => pipelineVersion);

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      await updateFieldAndFlush(tree!.instance() as TestNewRun, 'runName', 'test run name');
      await updateParamAndFlush(tree!.instance() as TestNewRun, 0, 'test param value');

      await waitFor(() => {
        expect(tree!.state()).toHaveProperty('runName', 'test run name');
      });

      await simulateAndFlush(tree!.find('#startNewRunBtn').hostNodes(), 'click');
      await waitFor(() => {
        expect(startRunSpy).toHaveBeenCalledTimes(1);
      });
      expect(startRunSpy).toHaveBeenLastCalledWith(
        expect.objectContaining({
          pipeline_spec: {
            parameters: [
              { name: 'param-1', value: 'test param value' },
              { name: 'param-2', value: 'prefilled value' },
            ],
          },
        }),
      );
    });

    it('copies pipeline from run in the start API call when cloning a run with embedded pipeline', async () => {
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.cloneFromRun}=${
        MOCK_RUN_WITH_EMBEDDED_PIPELINE.run!.id
      }`;

      getRunSpy.mockImplementation(() => MOCK_RUN_WITH_EMBEDDED_PIPELINE);

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();
      await waitFor(() => {
        expect((tree!.state() as any).workflowFromRun?.metadata?.name).toBe('embedded');
      });
      await waitFor(() => {
        expect(tree!.find('#startNewRunBtn').props()).toHaveProperty('disabled', false);
      });

      await simulateAndFlush(tree.find('#startNewRunBtn').hostNodes(), 'click');
      expect(startRunSpy).toHaveBeenCalledTimes(1);
      expect(startRunSpy).toHaveBeenLastCalledWith({
        description: '',
        name: 'Clone of ' + MOCK_RUN_WITH_EMBEDDED_PIPELINE.run!.name,
        pipeline_spec: {
          parameters: [],
          pipeline_id: undefined,
          workflow_manifest: '{"metadata":{"name":"embedded"},"parameters":[]}',
        },
        service_account: 'pipeline-runner',
        resource_references: [],
      });
      // TODO: verify route change happens
    });

    it('updates the pipeline params as user selects different pipelines', async () => {
      tree = await renderNewRunElement(
        <TestNewRun
          {...generateProps()}
          namespace=''
          existingPipelineId=''
          handlePipelineIdChange={vi.fn()}
          existingPipelineVersionId=''
          handlePipelineVersionIdChange={vi.fn()}
        />,
        { wrapInCommonWrapper: true },
      );

      const pipelineWithParams = newMockPipeline();
      const pipelineVersionWithParams = newMockPipelineVersion();
      pipelineWithParams.default_version = pipelineVersionWithParams;

      pipelineWithParams.id = 'pipeline-with-params-id';
      pipelineWithParams.display_name = pipelineWithParams.name = 'pipeline-with-params';
      pipelineVersionWithParams.id = 'pipeline-version-with-params-id';
      pipelineVersionWithParams.display_name = pipelineVersionWithParams.name =
        'pipeline-version-with-params';
      pipelineVersionWithParams.parameters = [
        { name: 'param-1', value: 'prefilled value 1' },
        { name: 'param-2', value: 'prefilled value 2' },
      ];

      const listPipelineSpy = vi.spyOn(Apis.pipelineServiceApi, 'listPipelines');
      listPipelineSpy.mockImplementation(() => {
        const response: ApiListPipelinesResponse = {
          pipelines: [pipelineWithParams],
          total_size: 1,
        };
        return response;
      });

      const choosePipelineButton = screen.getAllByText('Choose')[0];
      fireEvent.click(choosePipelineButton);

      getPipelineSpy.mockImplementationOnce(() => pipelineWithParams);
      getPipelineVersionSpy.mockImplementation(() => pipelineVersionWithParams);

      const expectedPipeline = await screen.findByText(pipelineWithParams.name);
      fireEvent.click(expectedPipeline);

      await waitFor(() => {
        expect(getPipelineSpy).toHaveBeenCalled();
      });

      const usePipelineButton = screen.getByText('Use this pipeline');
      fireEvent.click(usePipelineButton);

      await screen.findByDisplayValue(pipelineWithParams.name);
      await screen.findByDisplayValue(pipelineVersionWithParams.name);
      await screen.findByDisplayValue((content, _) =>
        content.startsWith(`Run of ${pipelineVersionWithParams.name}`),
      );
      await screen.findByLabelText('param-1');
      await screen.findByDisplayValue('prefilled value 1');
      await screen.findByLabelText('param-2');
      await screen.findByDisplayValue('prefilled value 2');
    }, 10000);

    it('trims whitespace from the pipeline params', async () => {
      tree = await renderNewRunElement(
        <TestNewRun
          {...generateProps()}
          namespace=''
          existingPipelineId=''
          handlePipelineIdChange={vi.fn()}
          existingPipelineVersionId=''
          handlePipelineVersionIdChange={vi.fn()}
        />,
        { wrapInCommonWrapper: true },
      );

      const pipelineWithParams = newMockPipeline();
      const pipelineVersionWithParams = newMockPipeline();
      pipelineVersionWithParams.id = 'pipeline-version-with-params';
      pipelineVersionWithParams.parameters = [
        { name: 'param-1', value: '  whitespace on either side  ' },
        { name: 'param-2', value: 'value 2' },
      ];

      const listPipelineSpy = vi.spyOn(Apis.pipelineServiceApi, 'listPipelines');
      listPipelineSpy.mockImplementation(() => {
        const response: ApiListPipelinesResponse = {
          pipelines: [pipelineWithParams],
          total_size: 1,
        };
        return response;
      });

      const choosePipelineButton = screen.getAllByText('Choose')[0];
      fireEvent.click(choosePipelineButton);

      getPipelineSpy.mockImplementationOnce(() => pipelineWithParams);
      getPipelineVersionSpy.mockImplementation(() => pipelineVersionWithParams);

      const expectedPipeline = await screen.findByText(pipelineWithParams.name);
      fireEvent.click(expectedPipeline);

      await waitFor(() => {
        expect(getPipelineSpy).toHaveBeenCalled();
      });

      const usePipelineButton = screen.getByText('Use this pipeline');
      fireEvent.click(usePipelineButton);

      await waitFor(() => {
        expect(getPipelineVersionSpy).toHaveBeenCalled();
      });

      const startNewRunBtn = screen.getByText('Start');
      await clickAndFlush(startNewRunBtn as HTMLElement);

      expect(startRunSpy).toHaveBeenCalledTimes(1);
      expect(startRunSpy).toHaveBeenLastCalledWith(
        expect.objectContaining({
          pipeline_spec: {
            parameters: [
              { name: 'param-1', value: 'whitespace on either side' },
              { name: 'param-2', value: 'value 2' },
            ],
          },
        }),
      );
    });

    it("sets the page to a busy state upon clicking 'Start'", async () => {
      const props = generateProps();
      props.location.search =
        `?${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}` +
        `&${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}` +
        `&${QUERY_PARAMS.pipelineVersionId}=${MOCK_PIPELINE_VERSION.id}`;
      let resolveStartRun: ((value: { id: string }) => void) | undefined;
      startRunSpy.mockImplementationOnce(
        () =>
          new Promise<{ id: string }>((resolve) => {
            resolveStartRun = resolve;
          }) as any,
      );

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await updateFieldAndFlush(tree.instance() as TestNewRun, 'runName', 'test run name');

      await act(async () => {
        tree.find('#startNewRunBtn').hostNodes().simulate('click');
      });

      expect(tree.state('isBeingStarted')).toBe(true);

      resolveStartRun?.({ id: 'new-run-id' });
      await flushPromisesInAct();
    });

    it('navigates to the ExperimentDetails page upon successful start if there was an experiment', async () => {
      const props = generateProps();
      props.location.search =
        `?${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}` +
        `&${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}` +
        `&${QUERY_PARAMS.pipelineVersionId}=${MOCK_PIPELINE_VERSION.id}`;

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await updateFieldAndFlush(tree.instance() as TestNewRun, 'runName', 'test run name');

      await simulateAndFlush(tree.find('#startNewRunBtn').hostNodes(), 'click');
      // The start APIs are called in a callback triggered by clicking 'Start', so we wait again
      await flushPromisesInAct();

      await waitFor(
        () =>
          expect(historyPushSpy).toHaveBeenCalledWith(
            RoutePage.EXPERIMENT_DETAILS.replace(
              ':' + RouteParams.experimentId,
              MOCK_EXPERIMENT.id!,
            ),
          ),
        { timeout: 10000 },
      );
    });

    it('navigates to the AllRuns page upon successful start if there was not an experiment', async () => {
      const props = generateProps();
      // No experiment in query params
      props.location.search = `?${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}&${QUERY_PARAMS.pipelineVersionId}=${MOCK_PIPELINE_VERSION.id}`;

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await updateFieldAndFlush(tree.instance() as TestNewRun, 'runName', 'test run name');

      await simulateAndFlush(tree.find('#startNewRunBtn').hostNodes(), 'click');
      // The start APIs are called in a callback triggered by clicking 'Start', so we wait again
      await flushPromisesInAct();

      await waitFor(() => expect(historyPushSpy).toHaveBeenCalledWith(RoutePage.RUNS), {
        timeout: 10000,
      });
    });

    it('shows an error dialog if Starting the new run fails', async () => {
      muteErrors();

      const props = generateProps();
      props.location.search =
        `?${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}` +
        `&${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}` +
        `&${QUERY_PARAMS.pipelineVersionId}=${MOCK_PIPELINE_VERSION.id}`;

      TestUtils.makeErrorResponseOnce(startRunSpy, 'test error message');

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await updateFieldAndFlush(tree.instance() as TestNewRun, 'runName', 'test run name');

      await simulateAndFlush(tree.find('#startNewRunBtn').hostNodes(), 'click');
      // The start APIs are called in a callback triggered by clicking 'Start', so we wait again
      await flushPromisesInAct();

      expect(updateDialogSpy).toHaveBeenCalledTimes(1);
      expect(updateDialogSpy.mock.calls[0][0]).toMatchObject({
        content: 'test error message',
        title: 'Run creation failed',
      });
    });

    it("shows an error dialog if 'Start' is clicked and the new run somehow has no pipeline", async () => {
      muteErrors();

      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}`;

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await updateFieldAndFlush(tree.instance() as TestNewRun, 'runName', 'test run name');

      await setStateAndFlush(tree, { errorMessage: '' });

      await simulateAndFlush(tree.find('#startNewRunBtn'), 'click');
      // The start APIs are called in a callback triggered by clicking 'Start', so we wait again
      await flushPromisesInAct();

      expect(updateDialogSpy).toHaveBeenCalledTimes(1);
      expect(updateDialogSpy.mock.calls[0][0]).toMatchObject({
        content: 'Cannot start run without pipeline version',
        title: 'Run creation failed',
      });
    });

    it('unsets the page to a busy state if starting run fails', async () => {
      muteErrors();

      const props = generateProps();
      props.location.search =
        `?${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}` +
        `&${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}` +
        `&${QUERY_PARAMS.pipelineVersionId}=${MOCK_PIPELINE_VERSION.id}`;

      TestUtils.makeErrorResponseOnce(startRunSpy, 'test error message');

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await updateFieldAndFlush(tree.instance() as TestNewRun, 'runName', 'test run name');

      await simulateAndFlush(tree.find('#startNewRunBtn').hostNodes(), 'click');
      // The start APIs are called in a callback triggered by clicking 'Start', so we wait again
      await flushPromisesInAct();

      expect(tree.state('isBeingStarted')).toBe(false);
    });

    it('shows snackbar confirmation after experiment is started', async () => {
      const props = generateProps();
      props.location.search =
        `?${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}` +
        `&${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}` +
        `&${QUERY_PARAMS.pipelineVersionId}=${MOCK_PIPELINE_VERSION.id}`;

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      await updateFieldAndFlush(tree.instance() as TestNewRun, 'runName', 'test run name');

      await simulateAndFlush(tree.find('#startNewRunBtn').hostNodes(), 'click');
      // The start APIs are called in a callback triggered by clicking 'Start', so we wait again
      await flushPromisesInAct();

      expect(updateSnackbarSpy).toHaveBeenLastCalledWith({
        message: 'Successfully started new Run: test run name',
        open: true,
      });
    });
  });

  describe('starting a new recurring run', () => {
    it('changes the title if the new run will recur, based on query param', async () => {
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.isRecurring}=1`;
      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(updateToolbarSpy).toHaveBeenLastCalledWith({
        actions: {},
        breadcrumbs: [{ displayName: 'Experiments', href: RoutePage.EXPERIMENTS }],
        pageTitle: 'Start a recurring run',
      });
    });

    it('includes additional trigger input fields if run will be recurring', async () => {
      TestNewRun.triggerOverride = FIXED_TRIGGER;
      const props = generateProps();
      props.location.search = `?${QUERY_PARAMS.isRecurring}=1`;
      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await flushPromisesInAct();

      expect(stableMuiSnapshotFragment(tree.getRenderResult().asFragment())).toMatchSnapshot();
    });

    it('retries the submitted recurring-run snapshot even when the form changes', async () => {
      getPipelineVersionSpy.mockImplementation(() => ({
        ...MOCK_PIPELINE_VERSION,
        parameters: [{ name: 'input', value: 'submitted' }],
      }));
      const props = generateProps();
      props.location.search =
        `?${QUERY_PARAMS.isRecurring}=1` +
        `&${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}` +
        `&${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}` +
        `&${QUERY_PARAMS.pipelineVersionId}=${MOCK_PIPELINE_VERSION.id}`;
      tree = await renderNewRunElement(<TestNewRun {...props} />);
      const instance = tree.instance() as TestNewRun;
      await flushPromisesInAct();
      await updateFieldAndFlush(instance, 'runName', 'submitted schedule');
      startJobSpy.mockRejectedValueOnce(
        new Response(
          JSON.stringify({
            code: 14,
            details: [
              {
                '@type': 'type.googleapis.com/google.rpc.ErrorInfo',
                domain: 'kubeflow.org',
                reason: 'SCHEDULE_HANDOFF_IN_PROGRESS',
              },
            ],
          }),
          { status: 503 },
        ),
      );
      vi.useFakeTimers();
      try {
        await act(async () => {
          fireEvent.click(screen.getByText('Start'));
        });
        expect(startJobSpy).toHaveBeenCalledTimes(1);
        const submitted = structuredClone(startJobSpy.mock.calls[0][0]);
        await act(async () => {
          instance._handleParamChange(0, 'edited while retrying');
          instance._updateRecurringRunState(false);
          await vi.advanceTimersByTimeAsync(1000);
        });
        expect(startJobSpy).toHaveBeenCalledTimes(2);
        expect(startJobSpy.mock.calls[1][0]).toEqual(submitted);
        expect(startRunSpy).not.toHaveBeenCalled();
        expect(historyPushSpy).toHaveBeenLastCalledWith(RoutePage.RECURRING_RUNS);
      } finally {
        vi.useRealTimers();
      }
    });

    it("sends a request to start a new recurring run with default periodic schedule when 'Start' is clicked", async () => {
      const props = generateProps();
      props.location.search =
        `?${QUERY_PARAMS.isRecurring}=1` +
        `&${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}` +
        `&${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}` +
        `&${QUERY_PARAMS.pipelineVersionId}=${MOCK_PIPELINE_VERSION.id}`;

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      const instance = tree.instance() as TestNewRun;
      await flushPromisesInAct();

      await updateFieldAndFlush(instance, 'runName', 'test run name');
      await updateFieldAndFlush(instance, 'description', 'test run description');
      await updateFieldAndFlush(instance, 'serviceAccount', 'service-account-name');

      await simulateAndFlush(tree.find('#startNewRunBtn').at(0), 'click');
      // The start APIs are called in a callback triggered by clicking 'Start', so we wait again
      await flushPromisesInAct();

      await waitFor(() => {
        expect(startJobSpy).toHaveBeenCalledTimes(1);
      });
      expect(startRunSpy).toHaveBeenCalledTimes(0);
      expect(startJobSpy).toHaveBeenLastCalledWith({
        description: 'test run description',
        enabled: true,
        max_concurrency: '10',
        name: 'test run name',
        no_catchup: false,
        pipeline_spec: {
          parameters: MOCK_PIPELINE.parameters,
        },
        service_account: 'service-account-name',
        resource_references: [
          {
            key: {
              id: MOCK_EXPERIMENT.id,
              type: ApiResourceType.EXPERIMENT,
            },
            relationship: ApiRelationship.OWNER,
          },
          {
            key: {
              id: MOCK_PIPELINE_VERSION.id,
              type: ApiResourceType.PIPELINE_VERSION,
            },
            relationship: ApiRelationship.CREATOR,
          },
        ],
        // Default trigger
        trigger: {
          periodic_schedule: {
            end_time: undefined,
            interval_second: '3600',
            start_time: undefined,
          },
        },
      });

      await waitFor(() => expect(historyPushSpy).toHaveBeenCalledWith(RoutePage.RECURRING_RUNS), {
        timeout: 10000,
      });
    });

    it('displays an error message if periodic schedule end date/time is earlier than start date/time', async () => {
      const props = generateProps();
      props.location.search =
        `?${QUERY_PARAMS.isRecurring}=1` +
        `&${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}` +
        `&${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}` +
        `&${QUERY_PARAMS.pipelineVersionId}=${MOCK_PIPELINE_VERSION.id}`;

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await setStateAndFlush(tree, {
        trigger: {
          periodic_schedule: {
            end_time: new Date(2018, 4, 1),
            start_time: new Date(2018, 5, 1),
          },
        },
      });
      await updateFieldAndFlush(tree.instance() as TestNewRun, 'runName', 'test run name');

      expect(tree.state('errorMessage')).toBe(
        'End date/time cannot be earlier than start date/time',
      );
    });

    it('displays an error message if cron schedule end date/time is earlier than start date/time', async () => {
      const props = generateProps();
      props.location.search =
        `?${QUERY_PARAMS.isRecurring}=1` +
        `&${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}` +
        `&${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}` +
        `&${QUERY_PARAMS.pipelineVersionId}=${MOCK_PIPELINE_VERSION.id}`;

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await setStateAndFlush(tree, {
        trigger: {
          cron_schedule: {
            end_time: new Date(2018, 4, 1),
            start_time: new Date(2018, 5, 1),
          },
        },
      });
      await updateFieldAndFlush(tree.instance() as TestNewRun, 'runName', 'test run name');

      expect(tree.state('errorMessage')).toBe(
        'End date/time cannot be earlier than start date/time',
      );
    });

    it('displays an error message if max concurrent runs is negative', async () => {
      const props = generateProps();
      props.location.search =
        `?${QUERY_PARAMS.isRecurring}=1` +
        `&${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}` +
        `&${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}` +
        `&${QUERY_PARAMS.pipelineVersionId}=${MOCK_PIPELINE_VERSION.id}`;

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await setStateAndFlush(tree, {
        maxConcurrentRuns: '-1',
        trigger: {
          periodic_schedule: {
            interval_second: '60',
          },
        },
      });
      await updateFieldAndFlush(tree.instance() as TestNewRun, 'runName', 'test run name');

      expect(tree.state('errorMessage')).toBe(
        'For triggered runs, maximum concurrent runs must be a positive number',
      );
    });

    it('displays an error message if max concurrent runs is not a number', async () => {
      const props = generateProps();
      props.location.search =
        `?${QUERY_PARAMS.isRecurring}=1` +
        `&${QUERY_PARAMS.experimentId}=${MOCK_EXPERIMENT.id}` +
        `&${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.id}` +
        `&${QUERY_PARAMS.pipelineVersionId}=${MOCK_PIPELINE_VERSION.id}`;

      tree = await renderNewRunElement(<TestNewRun {...props} />);
      await setStateAndFlush(tree, {
        maxConcurrentRuns: 'not a number',
        trigger: {
          periodic_schedule: {
            interval_second: '60',
          },
        },
      });
      await updateFieldAndFlush(tree.instance() as TestNewRun, 'runName', 'test run name');

      expect(tree.state('errorMessage')).toBe(
        'For triggered runs, maximum concurrent runs must be a positive number',
      );
    });
  });

  it('exits to a safe return path when one is present in the query params', async () => {
    const props = generateProps();
    props.location.search = `?${QUERY_PARAMS.returnTo}=${RoutePage.RECURRING_RUNS}`;

    tree = await renderNewRunElement(<TestNewRun {...props} />);
    await flushPromisesInAct();
    tree.find('#exitNewRunPageBtn').simulate('click');

    expect(historyPushSpy).toHaveBeenCalledWith(RoutePage.RECURRING_RUNS);
  });
});
