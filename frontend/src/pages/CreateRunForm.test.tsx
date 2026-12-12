/*
 * Copyright 2022 The Kubeflow Authors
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

import { type ComponentProps } from 'react';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import fs from 'node:fs';
import * as JsYaml from 'js-yaml';
import { testBestPractices } from 'src/TestUtils';
import { CommonTestWrapper } from 'src/TestWrapper';
import { ThemeProvider } from 'src/components/shell/ThemeProvider';
import {
  V2Experiment,
  V2ExperimentStorageState,
  V2ListExperimentsResponse,
} from 'src/apisv2/experiment';
import { V2Filter, V2PredicateOperation } from 'src/apisv2/filter';
import {
  V2Pipeline,
  V2PipelineVersion,
  V2ListPipelinesResponse,
  V2ListPipelineVersionsResponse,
} from 'src/apisv2/pipeline';
import { V2Run, V2RuntimeState } from 'src/apisv2/run';
import { V2RecurringRun, RecurringRunMode } from 'src/apisv2/recurringrun';
import { QUERY_PARAMS, RoutePage } from 'src/components/Router';
import { Apis } from 'src/lib/Apis';
import { convertYamlToV2PipelineSpec } from 'src/lib/v2/WorkflowUtils';
import CreateRunForm from 'src/pages/CreateRunForm';
import { PageProps } from 'src/pages/Page';
import { vi } from 'vitest';
import {
  ORIGINAL_TEST_PIPELINE,
  ORIGINAL_TEST_PIPELINE_ID,
  ORIGINAL_TEST_PIPELINE_NAME,
  ORIGINAL_TEST_PIPELINE_VERSION,
  ORIGINAL_TEST_PIPELINE_VERSION_ID,
  ORIGINAL_TEST_PIPELINE_VERSION_NAME,
  NEW_EXPERIMENT,
} from './__tests__/newRunTestFixtures';

const V2_XG_PIPELINESPEC_PATH = 'src/data/test/xgboost_sample_pipeline.yaml';
const v2XGYamlTemplateString = fs.readFileSync(V2_XG_PIPELINESPEC_PATH, 'utf8');
const v2XGPipelineSpec = convertYamlToV2PipelineSpec(v2XGYamlTemplateString);

const V2_LW_PIPELINESPEC_PATH = 'src/data/test/lightweight_python_functions_v2_pipeline_rev.yaml';
const v2LWYamlTemplateString = fs.readFileSync(V2_LW_PIPELINESPEC_PATH, 'utf8');
const v2LWPipelineSpec = convertYamlToV2PipelineSpec(v2LWYamlTemplateString);

testBestPractices();

describe('NewRunV2', () => {
  const TEST_RUN_ID = 'test-run-id';
  const TEST_RECURRING_RUN_ID = 'test-recurring-run-id';
  const OTHER_TEST_PIPELINE_VERSION_ID = 'other-test-pipeline-version-id';
  const OTHER_TEST_PIPELINE_VERSION_NAME = 'other-test-pipeline-version';
  const OTHER_TEST_PIPELINE_VERSION: V2PipelineVersion = {
    description: '',
    display_name: OTHER_TEST_PIPELINE_VERSION_NAME,
    pipeline_id: ORIGINAL_TEST_PIPELINE_ID,
    pipeline_version_id: OTHER_TEST_PIPELINE_VERSION_ID,
    pipeline_spec: v2LWPipelineSpec,
  };
  const NEW_TEST_PIPELINE_ID = 'new-test-pipeline-id';
  const NEW_TEST_PIPELINE_NAME = 'new-test-pipeline';
  const NEW_TEST_PIPELINE_VERSION_ID = 'new-test-pipeline-version-id';
  const NEW_TEST_PIPELINE_VERSION_NAME = 'new-test-pipeline-version';
  const NEW_TEST_PIPELINE: V2Pipeline = {
    created_at: new Date(2018, 8, 7, 6, 5, 4),
    description: '',
    display_name: NEW_TEST_PIPELINE_NAME,
    pipeline_id: NEW_TEST_PIPELINE_ID,
  };

  const NEW_TEST_PIPELINE_VERSION: V2PipelineVersion = {
    description: '',
    display_name: NEW_TEST_PIPELINE_VERSION_NAME,
    pipeline_id: NEW_TEST_PIPELINE_ID,
    pipeline_version_id: NEW_TEST_PIPELINE_VERSION_ID,
    pipeline_spec: v2LWPipelineSpec,
  };

  // Reponse from BE while POST a run for creating New UI-Run
  const API_UI_CREATED_NEW_RUN_DETAILS: V2Run = {
    created_at: new Date('2021-05-17T20:58:23.000Z'),
    description: 'V2 xgboost',
    finished_at: new Date('2021-05-18T21:01:23.000Z'),
    run_id: TEST_RUN_ID,
    display_name: 'Run of v2-xgboost-ilbo',
    pipeline_version_reference: {
      pipeline_id: ORIGINAL_TEST_PIPELINE_ID,
      pipeline_version_id: ORIGINAL_TEST_PIPELINE_VERSION_ID,
    },
    runtime_config: { parameters: { intParam: 123 }, pipeline_root: 'gs://dummy_pipeline_root' },
    scheduled_at: new Date('2021-05-17T20:58:23.000Z'),
    state: V2RuntimeState.SUCCEEDED,
  };

  // Reponse from BE while POST a run for cloning UI-Run
  const API_UI_CREATED_CLONING_RUN_DETAILS: V2Run = {
    created_at: new Date('2022-08-12T20:58:23.000Z'),
    description: 'V2 xgboost',
    finished_at: new Date('2022-08-12T21:01:23.000Z'),
    run_id: 'test-clone-ui-run-id',
    display_name: 'Clone of Run of v2-xgboost-ilbo',
    pipeline_version_reference: {
      pipeline_id: ORIGINAL_TEST_PIPELINE_ID,
      pipeline_version_id: ORIGINAL_TEST_PIPELINE_VERSION_ID,
    },
    runtime_config: { parameters: { intParam: 123 }, pipeline_root: 'gs://dummy_pipeline_root' },
    scheduled_at: new Date('2022-08-12T20:58:23.000Z'),
    state: V2RuntimeState.SUCCEEDED,
  };

  // Reponse from BE while SDK POST a new run for Creating run
  const API_SDK_CREATED_NEW_RUN_DETAILS: V2Run = {
    created_at: new Date('2021-05-17T20:58:23.000Z'),
    description: 'V2 xgboost',
    finished_at: new Date('2021-05-17T21:01:23.000Z'),
    run_id: 'test-clone-sdk-run-id',
    display_name: 'Run of v2-xgboost-ilbo',
    pipeline_spec: v2XGPipelineSpec,
    runtime_config: { parameters: { intParam: 123 }, pipeline_root: 'gs://dummy_pipeline_root' },
    scheduled_at: new Date('2021-05-17T20:58:23.000Z'),
    state: V2RuntimeState.SUCCEEDED,
  };

  // Reponse from BE while POST a run for cloning SDK-Run
  const API_SDK_CREATED_CLONING_RUN_DETAILS: V2Run = {
    created_at: new Date('2022-08-12T20:58:23.000Z'),
    description: 'V2 xgboost',
    finished_at: new Date('2022-08-12T21:01:23.000Z'),
    run_id: 'test-clone-sdk-run-id',
    display_name: 'Clone of Run of v2-xgboost-ilbo',
    pipeline_spec: v2XGPipelineSpec,
    runtime_config: { parameters: { intParam: 123 }, pipeline_root: 'gs://dummy_pipeline_root' },
    scheduled_at: new Date('2022-08-12T20:58:23.000Z'),
    state: V2RuntimeState.SUCCEEDED,
  };

  const API_UI_CREATED_NEW_RECURRING_RUN_DETAILS: V2RecurringRun = {
    created_at: new Date('2021-05-17T20:58:23.000Z'),
    description: 'V2 xgboost',
    display_name: 'Run of v2-xgboost-ilbo',
    pipeline_version_reference: {
      pipeline_id: ORIGINAL_TEST_PIPELINE_ID,
      pipeline_version_id: ORIGINAL_TEST_PIPELINE_VERSION_ID,
    },
    recurring_run_id: TEST_RECURRING_RUN_ID,
    runtime_config: { parameters: { intParam: 123 }, pipeline_root: 'gs://dummy_pipeline_root' },
    trigger: {
      periodic_schedule: { interval_second: '3600' },
    },
    max_concurrency: '10',
  };

  const API_UI_CREATED_CLONING_RECURRING_RUN_DETAILS: V2RecurringRun = {
    created_at: new Date('2023-01-04T20:58:23.000Z'),
    description: 'V2 xgboost',
    display_name: 'Clone of Run of v2-xgboost-ilbo',
    pipeline_version_reference: {
      pipeline_id: ORIGINAL_TEST_PIPELINE_ID,
      pipeline_version_id: ORIGINAL_TEST_PIPELINE_VERSION_ID,
    },
    recurring_run_id: 'test-clone-ui-recurring-run-id',
    runtime_config: { parameters: { intParam: 123 }, pipeline_root: 'gs://dummy_pipeline_root' },
    trigger: {
      periodic_schedule: { interval_second: '3600' },
    },
    max_concurrency: '10',
  };

  const API_SDK_CREATED_NEW_RECURRING_RUN_DETAILS: V2RecurringRun = {
    created_at: new Date('2021-05-17T20:58:23.000Z'),
    description: 'V2 xgboost',
    display_name: 'Run of v2-xgboost-ilbo',
    pipeline_spec: v2XGPipelineSpec,
    recurring_run_id: TEST_RECURRING_RUN_ID,
    runtime_config: { parameters: { intParam: 123 }, pipeline_root: 'gs://dummy_pipeline_root' },
    trigger: {
      periodic_schedule: { interval_second: '3600' },
    },
    max_concurrency: '10',
  };

  const API_SDK_CREATED_CLONING_RECURRING_RUN_DETAILS: V2RecurringRun = {
    created_at: new Date('2023-01-04T20:58:23.000Z'),
    description: 'V2 xgboost',
    display_name: 'Clone of Run of v2-xgboost-ilbo',
    pipeline_spec: v2XGPipelineSpec,
    recurring_run_id: 'test-clone-sdk-recurring-run-id',
    runtime_config: { parameters: { intParam: 123 }, pipeline_root: 'gs://dummy_pipeline_root' },
    trigger: {
      periodic_schedule: { interval_second: '3600' },
    },
    max_concurrency: '10',
  };

  const DEFAULT_EXPERIMENT: V2Experiment = {
    created_at: new Date('2022-07-14T21:26:58Z'),
    experiment_id: 'default-experiment-id',
    display_name: 'Default',
    storage_state: V2ExperimentStorageState.AVAILABLE,
  };

  const navigateSpy = vi.fn();
  const updateBannerSpy = vi.fn();
  const updateDialogSpy = vi.fn();
  const updateSnackbarSpy = vi.fn();
  const updateToolbarSpy = vi.fn();

  function buildCreateRunFormElement(
    overrides: Partial<ComponentProps<typeof CreateRunForm>> = {},
  ) {
    const props: ComponentProps<typeof CreateRunForm> = {
      ...generatePropsNewRun(),
      existingRunId: null,
      existingRun: undefined,
      existingRecurringRunId: null,
      existingRecurringRun: undefined,
      existingPipeline: ORIGINAL_TEST_PIPELINE,
      handlePipelineIdChange: vi.fn(),
      existingPipelineVersion: ORIGINAL_TEST_PIPELINE_VERSION,
      handlePipelineVersionIdChange: vi.fn(),
      templateString: v2XGYamlTemplateString,
      chosenExperiment: undefined,
      ...overrides,
    };
    return (
      <CommonTestWrapper>
        <ThemeProvider>
          <CreateRunForm {...props} />
        </ThemeProvider>
      </CommonTestWrapper>
    );
  }

  function renderCreateRunForm(overrides: Partial<ComponentProps<typeof CreateRunForm>> = {}) {
    return render(buildCreateRunFormElement(overrides));
  }

  // Clone-mode helpers: use generatePropsClonedRun() as the PageProps base and
  // default existingPipeline/existingPipelineVersion to undefined, matching how
  // clone runs work (pipeline info comes from the original run, not the URL).
  function buildClonedRunV2Element(overrides: Partial<ComponentProps<typeof CreateRunForm>> = {}) {
    const props: ComponentProps<typeof CreateRunForm> = {
      ...generatePropsClonedRun(),
      existingRunId: null,
      existingRun: undefined,
      existingRecurringRunId: null,
      existingRecurringRun: undefined,
      existingPipeline: undefined,
      handlePipelineIdChange: vi.fn(),
      existingPipelineVersion: undefined,
      handlePipelineVersionIdChange: vi.fn(),
      templateString: v2XGYamlTemplateString,
      chosenExperiment: undefined,
      ...overrides,
    };
    return (
      <CommonTestWrapper>
        <ThemeProvider>
          <CreateRunForm {...props} />
        </ThemeProvider>
      </CommonTestWrapper>
    );
  }

  function renderClonedRunV2(overrides: Partial<ComponentProps<typeof CreateRunForm>> = {}) {
    return render(buildClonedRunV2Element(overrides));
  }

  // For creating new run with no pipeline is selected (enter from run list)
  function generatePropsNoPipelineDef(eid: string | null): PageProps {
    return {
      navigate: navigateSpy,
      location: {
        pathname: RoutePage.NEW_RUN,
        search: eid ? `?${QUERY_PARAMS.experimentId}=${eid}` : `?${QUERY_PARAMS.experimentId}=`,
      } as any,
      params: {},
      toolbarProps: { actions: {}, breadcrumbs: [], pageTitle: 'Start a new run' },
      updateBanner: updateBannerSpy,
      updateDialog: updateDialogSpy,
      updateSnackbar: updateSnackbarSpy,
      updateToolbar: updateToolbarSpy,
    };
  }

  // For creating new run with pipeline definition (enter from pipeline details)
  function generatePropsNewRun(
    pid = ORIGINAL_TEST_PIPELINE_ID,
    vid = ORIGINAL_TEST_PIPELINE_VERSION_ID,
  ): PageProps {
    return {
      navigate: navigateSpy,
      location: {
        pathname: RoutePage.NEW_RUN,
        search: `?${QUERY_PARAMS.pipelineId}=${pid}&${QUERY_PARAMS.pipelineVersionId}=${vid}`,
      } as any,
      params: {},
      toolbarProps: { actions: {}, breadcrumbs: [], pageTitle: 'Start a new run' },
      updateBanner: updateBannerSpy,
      updateDialog: updateDialogSpy,
      updateSnackbar: updateSnackbarSpy,
      updateToolbar: updateToolbarSpy,
    };
  }

  // For clone run process
  function generatePropsClonedRun(): PageProps {
    return {
      navigate: navigateSpy,
      location: {
        pathname: RoutePage.NEW_RUN,
        search: `?${QUERY_PARAMS.cloneFromRun}=${TEST_RUN_ID}`,
      } as any,
      params: {},
      toolbarProps: { actions: {}, breadcrumbs: [], pageTitle: 'Clone a run' },
      updateBanner: updateBannerSpy,
      updateDialog: updateDialogSpy,
      updateSnackbar: updateSnackbarSpy,
      updateToolbar: updateToolbarSpy,
    };
  }

  beforeEach(() => {
    vi.clearAllMocks();
    vi.stubGlobal('matchMedia', (media: string) => ({
      media,
      matches: false,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    }));
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('Fulfill default run value (start a new run)', async () => {
    const getPipelineSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipeline');
    getPipelineSpy.mockResolvedValue(ORIGINAL_TEST_PIPELINE);
    const getPipelineVersionSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipelineVersion');
    getPipelineVersionSpy.mockResolvedValue(ORIGINAL_TEST_PIPELINE_VERSION);

    renderCreateRunForm();

    await screen.findByDisplayValue(ORIGINAL_TEST_PIPELINE_NAME);
    await screen.findByDisplayValue(ORIGINAL_TEST_PIPELINE_VERSION_NAME);
    await screen.findByDisplayValue((content, _) =>
      content.startsWith(`Run of ${ORIGINAL_TEST_PIPELINE_VERSION_NAME}`),
    );
  });

  it('exits to a safe return path when one is present in the query params', async () => {
    renderCreateRunForm({
      location: {
        pathname: RoutePage.NEW_RUN,
        search:
          `?${QUERY_PARAMS.pipelineId}=${ORIGINAL_TEST_PIPELINE_ID}` +
          `&${QUERY_PARAMS.pipelineVersionId}=${ORIGINAL_TEST_PIPELINE_VERSION_ID}` +
          `&${QUERY_PARAMS.returnTo}=${RoutePage.RECURRING_RUNS}`,
      } as any,
    });

    fireEvent.click(await screen.findByRole('button', { name: 'Cancel' }));

    expect(navigateSpy).toHaveBeenCalledWith(RoutePage.RECURRING_RUNS);
  });

  it('Submit run ', async () => {
    const getPipelineSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipeline');
    getPipelineSpy.mockResolvedValue(ORIGINAL_TEST_PIPELINE);
    const getPipelineVersionSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipelineVersion');
    getPipelineVersionSpy.mockResolvedValue(ORIGINAL_TEST_PIPELINE_VERSION);

    renderCreateRunForm();

    const startButton = await screen.findByRole('button', {
      name: /^(Start|Create recurring run)$/,
      exact: true,
    });
    expect(startButton.closest('button')?.disabled).toEqual(false);
  });

  it('allows updating the run name (start a new run)', async () => {
    const getPipelineSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipeline');
    getPipelineSpy.mockResolvedValue(ORIGINAL_TEST_PIPELINE);
    const getPipelineVersionSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipelineVersion');
    getPipelineVersionSpy.mockResolvedValue(ORIGINAL_TEST_PIPELINE_VERSION);

    renderCreateRunForm();

    const runNameInput = await screen.findByDisplayValue((content, _) =>
      content.startsWith(`Run of ${ORIGINAL_TEST_PIPELINE_VERSION_NAME}`),
    );
    fireEvent.change(runNameInput, { target: { value: 'Run with custom name' } });
    expect(runNameInput.closest('input')?.value).toBe('Run with custom name');
  });

  it('updates the default run name when the selected pipeline version changes', async () => {
    const { rerender } = renderCreateRunForm();

    await screen.findByDisplayValue((content, _) =>
      content.startsWith(`Run of ${ORIGINAL_TEST_PIPELINE_VERSION_NAME}`),
    );

    rerender(
      buildCreateRunFormElement({
        existingPipelineVersion: OTHER_TEST_PIPELINE_VERSION,
        templateString: v2LWYamlTemplateString,
      }),
    );

    expect(
      await screen.findByDisplayValue((content, _) =>
        content.startsWith(`Run of ${OTHER_TEST_PIPELINE_VERSION_NAME}`),
      ),
    ).toBeInTheDocument();
  });

  it('updates the displayed pipeline name when the selected pipeline prop changes', async () => {
    const { rerender } = renderCreateRunForm({ chosenExperiment: DEFAULT_EXPERIMENT });

    expect(await screen.findByDisplayValue(ORIGINAL_TEST_PIPELINE_NAME)).toBeInTheDocument();

    rerender(
      buildCreateRunFormElement({
        ...generatePropsNewRun(NEW_TEST_PIPELINE_ID, NEW_TEST_PIPELINE_VERSION_ID),
        existingPipeline: NEW_TEST_PIPELINE,
        existingPipelineVersion: NEW_TEST_PIPELINE_VERSION,
        templateString: v2LWYamlTemplateString,
        chosenExperiment: DEFAULT_EXPERIMENT,
      }),
    );

    expect(await screen.findByDisplayValue(NEW_TEST_PIPELINE_NAME)).toBeInTheDocument();
  });

  it('preserves a custom run name when the selected pipeline version changes', async () => {
    const { rerender } = renderCreateRunForm();

    const runNameInput = await screen.findByDisplayValue((content, _) =>
      content.startsWith(`Run of ${ORIGINAL_TEST_PIPELINE_VERSION_NAME}`),
    );
    fireEvent.change(runNameInput, { target: { value: 'Run with custom name' } });

    rerender(
      buildCreateRunFormElement({
        existingPipelineVersion: OTHER_TEST_PIPELINE_VERSION,
        templateString: v2LWYamlTemplateString,
      }),
    );

    expect(await screen.findByDisplayValue('Run with custom name')).toBeInTheDocument();
  });

  it('updates the displayed experiment name when the chosen experiment prop changes', async () => {
    const { rerender } = renderCreateRunForm({ chosenExperiment: DEFAULT_EXPERIMENT });

    expect(await screen.findByDisplayValue(DEFAULT_EXPERIMENT.display_name!)).toBeInTheDocument();

    rerender(
      buildCreateRunFormElement({
        chosenExperiment: NEW_EXPERIMENT,
      }),
    );

    expect(await screen.findByDisplayValue(NEW_EXPERIMENT.display_name!)).toBeInTheDocument();
  });

  it('resets parameter inputs when the selected template changes', async () => {
    const { rerender } = renderCreateRunForm({
      existingPipelineVersion: OTHER_TEST_PIPELINE_VERSION,
      templateString: v2LWYamlTemplateString,
    });

    const inputDictInput = await screen.findByLabelText('input_dict - dict');
    fireEvent.change(inputDictInput, { target: { value: '{"A":3}' } });
    expect(screen.getByDisplayValue('{"A":3}')).toBeInTheDocument();

    rerender(buildCreateRunFormElement());

    await waitFor(() => {
      expect(screen.queryByLabelText('input_dict - dict')).toBeNull();
    });

    expect(await screen.findByText('This pipeline has no parameters')).toBeInTheDocument();
  });

  it('falls back to empty template-derived state when template parsing fails', async () => {
    renderCreateRunForm({ templateString: 'pipelineInfo: [' });

    expect(await screen.findByText('This pipeline has no parameters')).toBeInTheDocument();
  });

  it('disables start button when pipeline version is selected but template is unavailable', async () => {
    renderCreateRunForm({ templateString: undefined });

    const startButton = screen.getByRole('button', {
      name: /^(Start|Create recurring run)$/,
      exact: true,
    });
    expect(startButton.closest('button')?.disabled).toEqual(true);
  });

  it('does not show a loading spinner when cloning a run with an undefined template', async () => {
    renderClonedRunV2({
      existingRunId: TEST_RUN_ID,
      existingRun: API_UI_CREATED_NEW_RUN_DETAILS,
      existingPipelineVersion: ORIGINAL_TEST_PIPELINE_VERSION,
      templateString: undefined,
    });

    expect(screen.queryByRole('progressbar')).toBeNull();
  });

  it('shows the cloned pipeline root after rerendering into clone mode', async () => {
    const { rerender } = renderCreateRunForm();

    fireEvent.click(screen.getByLabelText('Set custom pipeline root.'));
    fireEvent.change(screen.getByLabelText('pipeline-root'), {
      target: { value: 'gs://custom_pipeline_root' },
    });
    expect(screen.getByDisplayValue('gs://custom_pipeline_root')).toBeInTheDocument();

    rerender(
      buildCreateRunFormElement({
        existingRunId: TEST_RUN_ID,
        existingRun: API_UI_CREATED_NEW_RUN_DETAILS,
      }),
    );

    expect(await screen.findByDisplayValue('gs://dummy_pipeline_root')).toBeInTheDocument();
  });

  describe('starting a new run', () => {
    it('disable start button if no run name (start a new run)', async () => {
      const getPipelineSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipeline');
      getPipelineSpy.mockResolvedValue(ORIGINAL_TEST_PIPELINE);
      const getPipelineVersionSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipelineVersion');
      getPipelineVersionSpy.mockResolvedValue(ORIGINAL_TEST_PIPELINE_VERSION);

      renderCreateRunForm();

      const runNameInput = await screen.findByDisplayValue((content, _) =>
        content.startsWith(`Run of ${ORIGINAL_TEST_PIPELINE_VERSION_NAME}`),
      );
      fireEvent.change(runNameInput, { target: { value: '' } });

      const startButton = await screen.findByRole('button', {
        name: /^(Start|Create recurring run)$/,
        exact: true,
      });
      expect(startButton.closest('button')?.disabled).toEqual(true);
      expect(await screen.findByText('Run name cannot be empty.'));
    });

    it('submit a new run without parameter (create new run)', async () => {
      const getPipelineSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipeline');
      getPipelineSpy.mockResolvedValue(ORIGINAL_TEST_PIPELINE);
      const getPipelineVersionSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipelineVersion');
      getPipelineVersionSpy.mockResolvedValue(ORIGINAL_TEST_PIPELINE_VERSION);
      const createRunSpy = vi.spyOn(Apis.runServiceApiV2, 'createRun');
      createRunSpy.mockResolvedValue(API_UI_CREATED_NEW_RUN_DETAILS);

      renderCreateRunForm();

      const startButton = await screen.findByRole('button', {
        name: /^(Start|Create recurring run)$/,
        exact: true,
      });
      fireEvent.click(startButton);

      await waitFor(() => {
        expect(createRunSpy).toHaveBeenCalledWith(
          expect.objectContaining({
            description: '',
            pipeline_version_reference: {
              pipeline_id: ORIGINAL_TEST_PIPELINE_ID,
              pipeline_version_id: ORIGINAL_TEST_PIPELINE_VERSION_ID,
            },
            runtime_config: { parameters: {}, pipeline_root: 'minio://dummy_root' },
            service_account: '',
          }),
        );
      });
    }, 20000);

    it('submits root default parameters without waiting for child effect initialization', async () => {
      const createRunSpy = vi.spyOn(Apis.runServiceApiV2, 'createRun');
      createRunSpy.mockResolvedValue(API_UI_CREATED_NEW_RUN_DETAILS);

      renderCreateRunForm({
        existingPipelineVersion: OTHER_TEST_PIPELINE_VERSION,
        templateString: v2LWYamlTemplateString,
      });

      const messageInput = await screen.findByLabelText('message - string');
      fireEvent.change(messageInput, { target: { value: 'hello world' } });

      const startButton = await screen.findByRole('button', {
        name: /^(Start|Create recurring run)$/,
        exact: true,
      });
      await waitFor(() => {
        expect(startButton.closest('button')?.disabled).toEqual(false);
      });
      fireEvent.click(startButton);

      await waitFor(() => {
        expect(createRunSpy).toHaveBeenCalledWith(
          expect.objectContaining({
            pipeline_version_reference: {
              pipeline_id: ORIGINAL_TEST_PIPELINE_ID,
              pipeline_version_id: OTHER_TEST_PIPELINE_VERSION_ID,
            },
            runtime_config: {
              parameters: {
                input_dict: { A: 1, B: 2 },
                message: 'hello world',
              },
              pipeline_root: 'minio://dummy_root',
            },
          }),
        );
      });
    });
  });

  describe('choose a pipeline', () => {
    it('sets the pipeline from the selector modal when confirmed', async () => {
      const listPipelineSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'listPipelines');
      listPipelineSpy.mockImplementation(() => {
        const response: V2ListPipelinesResponse = {
          pipelines: [ORIGINAL_TEST_PIPELINE, NEW_TEST_PIPELINE],
          total_size: 2,
        };
        return response;
      });
      const getPipelineSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipeline');
      getPipelineSpy.mockImplementation(() => NEW_TEST_PIPELINE);

      const listPipelineVersionsSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'listPipelineVersions');
      listPipelineVersionsSpy.mockImplementation(() => {
        const response: V2ListPipelinesResponse = {
          pipeline_versions: [NEW_TEST_PIPELINE_VERSION],
          total_size: 1,
        };
        return response;
      });

      renderCreateRunForm({ namespace: 'test-ns', chosenExperiment: DEFAULT_EXPERIMENT });

      const choosePipelineButton = screen.getAllByText('Choose')[0];
      fireEvent.click(choosePipelineButton);

      const expectedPipeline = await screen.findByText(NEW_TEST_PIPELINE_NAME);
      fireEvent.click(expectedPipeline);

      await waitFor(() => {
        expect(getPipelineSpy).toHaveBeenCalled();
      });

      const usePipelineButton = screen.getByText('Use this pipeline');
      fireEvent.click(usePipelineButton);

      // After pipeline is selected, listPipelineVersions will be called to
      // retrieve the latest version.
      await waitFor(() => {
        expect(listPipelineVersionsSpy).toHaveBeenCalledWith(
          NEW_TEST_PIPELINE_ID,
          undefined,
          1,
          'created_at desc',
        );
      });

      screen.getByDisplayValue(NEW_TEST_PIPELINE_NAME);

      const chooseVersionBtn = screen.getAllByText('Choose')[1];
      // choose button for pipeline version is enabled after pipeline is selected
      expect(chooseVersionBtn.closest('button')?.disabled).toEqual(false);
    });
  });

  describe('choose a pipeline version', () => {
    it('sets the pipeline version from the selector modal when confirmed', async () => {
      const listPipelineVersionSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'listPipelineVersions');
      listPipelineVersionSpy.mockImplementation(() => {
        const response: V2ListPipelineVersionsResponse = {
          pipeline_versions: [ORIGINAL_TEST_PIPELINE_VERSION, OTHER_TEST_PIPELINE_VERSION],
          total_size: 2,
        };
        return response;
      });
      const getPipelineVersionSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipelineVersion');
      getPipelineVersionSpy.mockImplementation(() => OTHER_TEST_PIPELINE_VERSION);

      renderCreateRunForm({ namespace: 'test-ns', chosenExperiment: DEFAULT_EXPERIMENT });

      const choosePipelineVersionBtn = screen.getAllByText('Choose')[1];
      fireEvent.click(choosePipelineVersionBtn);

      const expectedPipelineVersion = await screen.findByText(OTHER_TEST_PIPELINE_VERSION_NAME);
      fireEvent.click(expectedPipelineVersion);

      await waitFor(() => {
        expect(getPipelineVersionSpy).toHaveBeenCalled();
      });

      const usePipelineVersionBtn = screen.getByText('Use this pipeline version');
      fireEvent.click(usePipelineVersionBtn);

      screen.getByDisplayValue(OTHER_TEST_PIPELINE_VERSION_NAME);
    });
  });

  describe('choose an experiment', () => {
    it('lists available experiments by namespace if available', async () => {
      const listExperimentSpy = vi.spyOn(Apis.experimentServiceApiV2, 'listExperiments');
      listExperimentSpy.mockImplementation(() => {
        const response: V2ListPipelinesResponse = {
          experiments: [DEFAULT_EXPERIMENT, NEW_EXPERIMENT],
          total_size: 2,
        };
        return response;
      });

      renderCreateRunForm({ namespace: 'test-ns', chosenExperiment: DEFAULT_EXPERIMENT });

      const chooseExperimentButton = screen.getAllByText('Choose')[2];
      fireEvent.click(chooseExperimentButton);

      await waitFor(() => {
        expect(listExperimentSpy).toHaveBeenCalledWith(
          '',
          20,
          'created_at desc',
          encodeURIComponent(
            JSON.stringify({
              predicates: [
                {
                  key: 'storage_state',
                  operation: V2PredicateOperation.NOT_EQUALS,
                  string_value: V2ExperimentStorageState.ARCHIVED.toString(),
                },
              ],
            } as V2Filter),
          ),
          'test-ns',
        );
      });
    });

    it('sets the experiment from the selector modal when confirmed', async () => {
      const listExperimentSpy = vi.spyOn(Apis.experimentServiceApiV2, 'listExperiments');
      listExperimentSpy.mockImplementation(() => {
        const response: V2ListExperimentsResponse = {
          experiments: [DEFAULT_EXPERIMENT, NEW_EXPERIMENT],
          total_size: 2,
        };
        return response;
      });
      const getExperimentSpy = vi.spyOn(Apis.experimentServiceApiV2, 'getExperiment');
      getExperimentSpy.mockImplementation(() => NEW_EXPERIMENT);

      renderCreateRunForm({ chosenExperiment: DEFAULT_EXPERIMENT });

      const chooseExperimentButton = screen.getAllByText('Choose')[2];
      fireEvent.click(chooseExperimentButton);

      const expectedExperiment = await screen.findByText('new-experiment');
      fireEvent.click(expectedExperiment);

      await waitFor(() => {
        expect(getExperimentSpy).toHaveBeenCalled();
      });

      const useExperimentButton = screen.getByText('Use this experiment');
      fireEvent.click(useExperimentButton);

      screen.getByDisplayValue('new-experiment');
    });
  });

  describe('async selector lifecycle', () => {
    function deferred<T>() {
      let resolve!: (value: T) => void;
      let reject!: (error: Error) => void;
      const promise = new Promise<T>((done, fail) => {
        resolve = done;
        reject = fail;
      });
      return { promise, resolve, reject };
    }

    function mockVersionList() {
      vi.spyOn(Apis.pipelineServiceApiV2, 'listPipelineVersions').mockResolvedValue({
        pipeline_versions: [ORIGINAL_TEST_PIPELINE_VERSION, OTHER_TEST_PIPELINE_VERSION],
      });
    }

    function mockExperimentList() {
      vi.spyOn(Apis.experimentServiceApiV2, 'listExperiments').mockResolvedValue({
        experiments: [DEFAULT_EXPERIMENT, NEW_EXPERIMENT],
      });
    }

    it.each(['success', 'failure'])(
      'keeps the latest version choice after an older %s',
      async (result) => {
        mockVersionList();
        const old = deferred<V2PipelineVersion>();
        vi.spyOn(Apis.pipelineServiceApiV2, 'getPipelineVersion')
          .mockReturnValueOnce(old.promise)
          .mockResolvedValueOnce(OTHER_TEST_PIPELINE_VERSION);
        const changed = vi.fn();
        renderCreateRunForm({ handlePipelineVersionIdChange: changed });
        fireEvent.click(document.getElementById('choosePipelineVersionBtn')!);
        fireEvent.click(
          await within(screen.getByRole('dialog')).findByText(ORIGINAL_TEST_PIPELINE_VERSION_NAME),
        );
        expect(screen.getByRole('button', { name: 'Use this pipeline version' })).toBeDisabled();
        fireEvent.click(
          within(screen.getByRole('dialog')).getByText(OTHER_TEST_PIPELINE_VERSION_NAME),
        );
        await waitFor(() =>
          expect(screen.getByRole('button', { name: 'Use this pipeline version' })).toBeEnabled(),
        );
        await act(async () => {
          if (result === 'success') old.resolve(ORIGINAL_TEST_PIPELINE_VERSION);
          else old.reject(new Error('Stale version failure'));
        });
        fireEvent.click(screen.getByRole('button', { name: 'Use this pipeline version' }));
        expect(changed).toHaveBeenLastCalledWith(OTHER_TEST_PIPELINE_VERSION_ID);
        expect(updateDialogSpy).not.toHaveBeenCalled();
      },
    );

    it('discards a version choice when canceled and when its pipeline changes', async () => {
      mockVersionList();
      const old = deferred<V2PipelineVersion>();
      vi.spyOn(Apis.pipelineServiceApiV2, 'getPipelineVersion')
        .mockResolvedValueOnce(OTHER_TEST_PIPELINE_VERSION)
        .mockReturnValueOnce(old.promise);
      const view = renderCreateRunForm();
      fireEvent.click(document.getElementById('choosePipelineVersionBtn')!);
      fireEvent.click(
        await within(screen.getByRole('dialog')).findByText(OTHER_TEST_PIPELINE_VERSION_NAME),
      );
      await waitFor(() =>
        expect(screen.getByRole('button', { name: 'Use this pipeline version' })).toBeEnabled(),
      );
      fireEvent.click(document.getElementById('cancelPipelineVersionSelectionBtn')!);
      fireEvent.click(document.getElementById('choosePipelineVersionBtn')!);
      expect(screen.getByRole('button', { name: 'Use this pipeline version' })).toBeDisabled();
      fireEvent.click(
        await within(screen.getByRole('dialog')).findByText(ORIGINAL_TEST_PIPELINE_VERSION_NAME),
      );
      view.rerender(buildCreateRunFormElement({ existingPipeline: NEW_TEST_PIPELINE }));
      await act(async () => {
        old.resolve(ORIGINAL_TEST_PIPELINE_VERSION);
      });
      fireEvent.click(document.getElementById('choosePipelineVersionBtn')!);
      await within(screen.getByRole('dialog')).findByText(OTHER_TEST_PIPELINE_VERSION_NAME);
      expect(screen.getByRole('button', { name: 'Use this pipeline version' })).toBeDisabled();
    });

    it('keeps the latest experiment choice when detail reads finish in reverse order', async () => {
      mockExperimentList();
      const old = deferred<V2Experiment>();
      vi.spyOn(Apis.experimentServiceApiV2, 'getExperiment')
        .mockReturnValueOnce(old.promise)
        .mockResolvedValueOnce(NEW_EXPERIMENT);
      renderCreateRunForm();
      fireEvent.click(document.getElementById('chooseExperimentBtn')!);
      fireEvent.click(await within(screen.getByRole('dialog')).findByText('Default'));
      fireEvent.click(within(screen.getByRole('dialog')).getByText('new-experiment'));
      await waitFor(() =>
        expect(screen.getByRole('button', { name: 'Use this experiment' })).toBeEnabled(),
      );
      await act(async () => {
        old.resolve(DEFAULT_EXPERIMENT);
      });
      fireEvent.click(screen.getByRole('button', { name: 'Use this experiment' }));
      expect(screen.getByRole('textbox', { name: 'Experiment' })).toHaveValue('new-experiment');
    });

    it.each(['success', 'error'])(
      'ignores chooser %s during experiment creation',
      async (outcome) => {
        mockExperimentList();
        const read = deferred<V2Experiment>();
        vi.spyOn(Apis.experimentServiceApiV2, 'getExperiment').mockReturnValueOnce(read.promise);
        renderCreateRunForm();
        fireEvent.click(document.getElementById('chooseExperimentBtn')!);
        fireEvent.click(await within(screen.getByRole('dialog')).findByText('Default'));
        fireEvent.click(screen.getByRole('button', { name: 'Create new experiment' }));
        await act(async () => {
          if (outcome === 'success') read.resolve(DEFAULT_EXPERIMENT);
          else read.reject(new Error('Old experiment choice'));
        });
        fireEvent.click(
          await within(screen.getByRole('dialog')).findByRole('button', { name: 'Cancel' }),
        );
        expect(screen.getByRole('button', { name: 'Use this experiment' })).toBeDisabled();
        expect(updateDialogSpy).not.toHaveBeenCalled();
      },
    );

    it('invalidates experiment reads on cancel/reopen and namespace change', async () => {
      mockExperimentList();
      const canceled = deferred<V2Experiment>();
      const oldScope = deferred<V2Experiment>();
      vi.spyOn(Apis.experimentServiceApiV2, 'getExperiment')
        .mockReturnValueOnce(canceled.promise)
        .mockReturnValueOnce(oldScope.promise);
      const view = renderCreateRunForm({ namespace: 'team-a' });
      fireEvent.click(document.getElementById('chooseExperimentBtn')!);
      fireEvent.click(await within(screen.getByRole('dialog')).findByText('Default'));
      fireEvent.click(document.getElementById('cancelExperimentSelectionBtn')!);
      fireEvent.click(document.getElementById('chooseExperimentBtn')!);
      await act(async () => {
        canceled.resolve(DEFAULT_EXPERIMENT);
      });
      expect(screen.getByRole('button', { name: 'Use this experiment' })).toBeDisabled();
      fireEvent.click(await within(screen.getByRole('dialog')).findByText('new-experiment'));
      view.rerender(buildCreateRunFormElement({ namespace: 'team-b' }));
      await act(async () => {
        oldScope.reject(new Error('Old namespace error'));
      });
      fireEvent.click(document.getElementById('chooseExperimentBtn')!);
      await within(screen.getByRole('dialog')).findByText('Default');
      expect(screen.getByRole('button', { name: 'Use this experiment' })).toBeDisabled();
      expect(updateDialogSpy).not.toHaveBeenCalled();
    });

    it('reports a current detail error and keeps confirmation disabled until recovery', async () => {
      mockExperimentList();
      vi.spyOn(Apis.experimentServiceApiV2, 'getExperiment')
        .mockRejectedValueOnce(new Error('Current selection failure'))
        .mockResolvedValueOnce(NEW_EXPERIMENT);
      renderCreateRunForm();
      fireEvent.click(document.getElementById('chooseExperimentBtn')!);
      fireEvent.click(await within(screen.getByRole('dialog')).findByText('Default'));
      await waitFor(() =>
        expect(updateDialogSpy).toHaveBeenCalledWith(
          expect.objectContaining({
            title: 'Unable to select experiment',
            content: 'Current selection failure',
          }),
        ),
      );
      expect(screen.getByRole('button', { name: 'Use this experiment' })).toBeDisabled();
      fireEvent.click(within(screen.getByRole('dialog')).getByText('new-experiment'));
      await waitFor(() =>
        expect(screen.getByRole('button', { name: 'Use this experiment' })).toBeEnabled(),
      );
    });

    it('does not commit a slow pipeline lookup over a newer confirmed pipeline', async () => {
      vi.spyOn(Apis.pipelineServiceApiV2, 'listPipelines').mockResolvedValue({
        pipelines: [ORIGINAL_TEST_PIPELINE, NEW_TEST_PIPELINE],
      });
      vi.spyOn(Apis.pipelineServiceApiV2, 'getPipeline').mockImplementation(async (id) =>
        id === ORIGINAL_TEST_PIPELINE_ID ? ORIGINAL_TEST_PIPELINE : NEW_TEST_PIPELINE,
      );
      const old = deferred<V2ListPipelineVersionsResponse>();
      vi.spyOn(Apis.pipelineServiceApiV2, 'listPipelineVersions')
        .mockReturnValueOnce(old.promise)
        .mockResolvedValueOnce({ pipeline_versions: [NEW_TEST_PIPELINE_VERSION] });
      const changed = vi.fn();
      renderCreateRunForm({ handlePipelineIdChange: changed });
      for (const name of [ORIGINAL_TEST_PIPELINE_NAME, NEW_TEST_PIPELINE_NAME]) {
        fireEvent.click(document.getElementById('choosePipelineBtn')!);
        fireEvent.click(await within(screen.getByRole('dialog')).findByText(name));
        await waitFor(() =>
          expect(screen.getByRole('button', { name: 'Use this pipeline' })).toBeEnabled(),
        );
        fireEvent.click(screen.getByRole('button', { name: 'Use this pipeline' }));
      }
      await waitFor(() => expect(changed).toHaveBeenCalledWith(NEW_TEST_PIPELINE_ID));
      await act(async () => {
        old.resolve({ pipeline_versions: [ORIGINAL_TEST_PIPELINE_VERSION] });
      });
      expect(changed).toHaveBeenCalledTimes(1);
      expect(screen.getByRole('textbox', { name: 'Pipeline', exact: true })).toHaveValue(
        NEW_TEST_PIPELINE_NAME,
      );
    });

    it.each(['namespace change', 'unmount'])(
      'ignores a pending latest-version read after %s',
      async (reason) => {
        vi.spyOn(Apis.pipelineServiceApiV2, 'listPipelines').mockResolvedValue({
          pipelines: [NEW_TEST_PIPELINE],
        });
        vi.spyOn(Apis.pipelineServiceApiV2, 'getPipeline').mockResolvedValue(NEW_TEST_PIPELINE);
        const pending = deferred<V2ListPipelineVersionsResponse>();
        const versions = vi
          .spyOn(Apis.pipelineServiceApiV2, 'listPipelineVersions')
          .mockReturnValueOnce(pending.promise);
        const changed = vi.fn();
        const view = renderCreateRunForm({ namespace: 'team-a', handlePipelineIdChange: changed });
        fireEvent.click(document.getElementById('choosePipelineBtn')!);
        fireEvent.click(
          await within(screen.getByRole('dialog')).findByText(NEW_TEST_PIPELINE_NAME),
        );
        await waitFor(() =>
          expect(screen.getByRole('button', { name: 'Use this pipeline' })).toBeEnabled(),
        );
        fireEvent.click(screen.getByRole('button', { name: 'Use this pipeline' }));
        await waitFor(() => expect(versions).toHaveBeenCalled());
        if (reason === 'unmount') view.unmount();
        else
          view.rerender(
            buildCreateRunFormElement({ namespace: 'team-b', handlePipelineIdChange: changed }),
          );
        await act(async () => {
          pending.resolve({ pipeline_versions: [NEW_TEST_PIPELINE_VERSION] });
        });
        expect(changed).not.toHaveBeenCalled();
        expect(navigateSpy).not.toHaveBeenCalled();
      },
    );
  });

  describe('creating a recurring run', () => {
    it('submits a new recurring run', async () => {
      const createRecurringRunSpy = vi.spyOn(Apis.recurringRunServiceApi, 'createRecurringRun');
      createRecurringRunSpy.mockResolvedValue(API_UI_CREATED_NEW_RECURRING_RUN_DETAILS);

      renderCreateRunForm({ chosenExperiment: DEFAULT_EXPERIMENT });

      const recurringSwitcher = screen.getByLabelText('Recurring');
      fireEvent.click(recurringSwitcher);
      screen.getByRole('combobox', { name: 'Repeat' });

      const startButton = await screen.findByRole('button', {
        name: /^(Start|Create recurring run)$/,
        exact: true,
      });
      // Because start button is set false by default
      await waitFor(() => {
        expect(startButton.closest('button')?.disabled).toEqual(false);
      });
      fireEvent.click(startButton);

      await waitFor(() => {
        expect(createRecurringRunSpy).toHaveBeenCalledWith(
          expect.objectContaining({
            max_concurrency: '10',
            mode: RecurringRunMode.ENABLE,
            trigger: {
              periodic_schedule: {
                interval_second: '3600',
              },
            },
          }),
        );
      });

      await waitFor(() => {
        expect(updateSnackbarSpy).toHaveBeenLastCalledWith({
          message: 'Successfully started new recurring Run: Run of v2-xgboost-ilbo',
          open: true,
        });
      });
    }, 20000);

    it('enables to change the trigger parameters.', async () => {
      const createRecurringRunSpy = vi.spyOn(Apis.recurringRunServiceApi, 'createRecurringRun');
      createRecurringRunSpy.mockResolvedValue(API_UI_CREATED_NEW_RECURRING_RUN_DETAILS);

      renderCreateRunForm({ chosenExperiment: DEFAULT_EXPERIMENT });

      const recurringSwitcher = screen.getByLabelText('Recurring');
      fireEvent.click(recurringSwitcher);

      const maxConcurrenyParam = screen.getByDisplayValue('10');
      fireEvent.change(maxConcurrenyParam, { target: { value: '5' } });

      const timeCountParam = screen.getByDisplayValue('1');
      fireEvent.change(timeCountParam, { target: { value: '5' } });

      fireEvent.change(screen.getByRole('combobox', { name: 'Interval unit' }), {
        target: { value: 'Minute' },
      });

      const startButton = await screen.findByRole('button', {
        name: /^(Start|Create recurring run)$/,
        exact: true,
      });
      // Because start button is set false by default
      await waitFor(() => {
        expect(startButton.closest('button')?.disabled).toEqual(false);
      });
      fireEvent.click(startButton);

      await waitFor(() => {
        expect(createRecurringRunSpy).toHaveBeenCalledWith(
          expect.objectContaining({
            max_concurrency: '5',
            mode: RecurringRunMode.ENABLE,
            trigger: {
              periodic_schedule: {
                interval_second: '300',
              },
            },
          }),
        );
      });
    });

    it('disables the start button if max concurrent run is invalid input (non-integer)', async () => {
      renderCreateRunForm({ chosenExperiment: DEFAULT_EXPERIMENT });

      const recurringSwitcher = screen.getByLabelText('Recurring');
      fireEvent.click(recurringSwitcher);

      const maxConcurrenyParam = screen.getByDisplayValue('10');
      fireEvent.change(maxConcurrenyParam, { target: { value: '10a' } });

      const startButton = await screen.findByRole('button', {
        name: /^(Start|Create recurring run)$/,
        exact: true,
      });
      await waitFor(() => {
        expect(startButton.closest('button')?.disabled).toEqual(true);
      });
    });

    it('disables the start button if max concurrent run is invalid input (negative integer)', async () => {
      renderCreateRunForm({ chosenExperiment: DEFAULT_EXPERIMENT });

      const recurringSwitcher = screen.getByLabelText('Recurring');
      fireEvent.click(recurringSwitcher);

      const maxConcurrenyParam = screen.getByDisplayValue('10');
      fireEvent.change(maxConcurrenyParam, { target: { value: '-10' } });

      const startButton = await screen.findByRole('button', {
        name: /^(Start|Create recurring run)$/,
        exact: true,
      });
      await waitFor(() => {
        expect(startButton.closest('button')?.disabled).toEqual(true);
      });
    });
  });

  describe('cloning an existing run', () => {
    it('only shows clone run name from original run', () => {
      renderClonedRunV2({
        existingRunId: TEST_RUN_ID,
        existingRun: API_UI_CREATED_NEW_RUN_DETAILS,
      });
      screen.findByDisplayValue(`Clone of ${API_UI_CREATED_NEW_RUN_DETAILS.display_name}`);
    });

    it('submits a run (clone UI-created run)', async () => {
      const createRunSpy = vi.spyOn(Apis.runServiceApiV2, 'createRun');
      createRunSpy.mockResolvedValue(API_UI_CREATED_CLONING_RUN_DETAILS);

      renderClonedRunV2({
        existingRunId: TEST_RUN_ID,
        existingRun: API_UI_CREATED_NEW_RUN_DETAILS,
      });

      const startButton = await screen.findByRole('button', {
        name: /^(Start|Create recurring run)$/,
        exact: true,
      });
      // Because start button is set false by default
      await waitFor(() => {
        expect(startButton.closest('button')?.disabled).toEqual(false);
      });
      fireEvent.click(startButton);

      await waitFor(() => {
        expect(createRunSpy).toHaveBeenCalledWith(
          expect.objectContaining({
            description: '',
            display_name: 'Clone of Run of v2-xgboost-ilbo',
            pipeline_version_reference: {
              pipeline_id: ORIGINAL_TEST_PIPELINE_ID,
              pipeline_version_id: ORIGINAL_TEST_PIPELINE_VERSION_ID,
            },
            runtime_config: {
              parameters: { intParam: 123 },
              pipeline_root: 'gs://dummy_pipeline_root',
            },
            service_account: '',
          }),
        );
      });
    });

    it('submits a run (clone SDK-created run)', async () => {
      const createRunSpy = vi.spyOn(Apis.runServiceApiV2, 'createRun');
      createRunSpy.mockResolvedValue(API_SDK_CREATED_CLONING_RUN_DETAILS);

      renderClonedRunV2({
        existingRunId: TEST_RUN_ID,
        existingRun: API_SDK_CREATED_NEW_RUN_DETAILS,
      });

      const startButton = await screen.findByRole('button', {
        name: /^(Start|Create recurring run)$/,
        exact: true,
      });
      // Because start button is set false by default
      await waitFor(() => {
        expect(startButton.closest('button')?.disabled).toEqual(false);
      });
      fireEvent.click(startButton);

      await waitFor(() => {
        expect(createRunSpy).toHaveBeenCalledWith(
          expect.objectContaining({
            description: '',
            display_name: 'Clone of Run of v2-xgboost-ilbo',
            pipeline_spec: JsYaml.load(v2XGYamlTemplateString),
            runtime_config: {
              parameters: { intParam: 123 },
              pipeline_root: 'gs://dummy_pipeline_root',
            },
            service_account: '',
          }),
        );
      });
    });
  });

  describe('clone an existing recurring run', () => {
    it('submits a recurring run with same runtimeConfig and trigger from clone UI-created recurring run', async () => {
      const createRecurringRunSpy = vi.spyOn(Apis.recurringRunServiceApi, 'createRecurringRun');
      createRecurringRunSpy.mockResolvedValue(API_UI_CREATED_CLONING_RECURRING_RUN_DETAILS);

      renderClonedRunV2({
        existingRecurringRunId: TEST_RECURRING_RUN_ID,
        existingRecurringRun: API_UI_CREATED_NEW_RECURRING_RUN_DETAILS,
      });

      const startButton = await screen.findByRole('button', {
        name: /^(Start|Create recurring run)$/,
        exact: true,
      });
      // Because start button is set false by default
      await waitFor(() => {
        expect(startButton.closest('button')?.disabled).toEqual(false);
      });
      fireEvent.click(startButton);

      await waitFor(() => {
        expect(createRecurringRunSpy).toHaveBeenCalledWith(
          expect.objectContaining({
            description: '',
            display_name: 'Clone of Run of v2-xgboost-ilbo',
            pipeline_version_reference: {
              pipeline_id: ORIGINAL_TEST_PIPELINE_ID,
              pipeline_version_id: ORIGINAL_TEST_PIPELINE_VERSION_ID,
            },
            runtime_config: {
              parameters: { intParam: 123 },
              pipeline_root: 'gs://dummy_pipeline_root',
            },
            trigger: {
              periodic_schedule: { interval_second: '3600' },
            },
            max_concurrency: '10',
          }),
        );
      });

      await waitFor(() => {
        expect(updateSnackbarSpy).toHaveBeenLastCalledWith({
          message: 'Successfully started new recurring Run: Clone of Run of v2-xgboost-ilbo',
          open: true,
        });
      });
    });

    it('submits a recurring run with same runtimeConfig and trigger from clone SDK-created recurring run', async () => {
      const createRecurringRunSpy = vi.spyOn(Apis.recurringRunServiceApi, 'createRecurringRun');
      createRecurringRunSpy.mockResolvedValue(API_SDK_CREATED_CLONING_RECURRING_RUN_DETAILS);

      renderClonedRunV2({
        existingRecurringRunId: TEST_RECURRING_RUN_ID,
        existingRecurringRun: API_SDK_CREATED_NEW_RECURRING_RUN_DETAILS,
      });

      const startButton = await screen.findByRole('button', {
        name: /^(Start|Create recurring run)$/,
        exact: true,
      });
      // Because start button is set false by default
      await waitFor(() => {
        expect(startButton.closest('button')?.disabled).toEqual(false);
      });
      fireEvent.click(startButton);

      await waitFor(() => {
        expect(createRecurringRunSpy).toHaveBeenCalledWith(
          expect.objectContaining({
            description: '',
            display_name: 'Clone of Run of v2-xgboost-ilbo',
            pipeline_spec: JsYaml.load(v2XGYamlTemplateString),
            runtime_config: {
              parameters: { intParam: 123 },
              pipeline_root: 'gs://dummy_pipeline_root',
            },
            trigger: {
              periodic_schedule: { interval_second: '3600' },
            },
            max_concurrency: '10',
          }),
        );
      });

      await waitFor(() => {
        expect(updateSnackbarSpy).toHaveBeenLastCalledWith({
          message: 'Successfully started new recurring Run: Clone of Run of v2-xgboost-ilbo',
          open: true,
        });
      });
    });
  });

  describe('error dialog uses the submitted run type', () => {
    it('shows "Recurring run creation failed" even if user flips radio to one-off before rejection', async () => {
      let rejectRecurringRun!: (reason: unknown) => void;
      const createRecurringRunSpy = vi.spyOn(Apis.recurringRunServiceApi, 'createRecurringRun');
      createRecurringRunSpy.mockReturnValue(
        new Promise((_resolve, reject) => {
          rejectRecurringRun = reject;
        }),
      );

      renderCreateRunForm({ chosenExperiment: DEFAULT_EXPERIMENT });

      const recurringSwitcher = screen.getByLabelText('Recurring');
      fireEvent.click(recurringSwitcher);

      const startButton = await screen.findByRole('button', {
        name: /^(Start|Create recurring run)$/,
        exact: true,
      });
      await waitFor(() => {
        expect(startButton.closest('button')?.disabled).toEqual(false);
      });
      fireEvent.click(startButton);

      await waitFor(() => {
        expect(createRecurringRunSpy).toHaveBeenCalled();
      });

      // Flip to one-off while the recurring run request is still in flight
      const oneOffSwitcher = screen.getByLabelText('One-off');
      fireEvent.click(oneOffSwitcher);

      // Now reject the in-flight recurring run request
      rejectRecurringRun(new Error('simulated failure'));

      await waitFor(() => {
        expect(updateDialogSpy).toHaveBeenCalledWith(
          expect.objectContaining({
            title: 'Recurring run creation failed',
          }),
        );
      });
    });
  });

  describe('"Always Use Latest" checkbox functionality', () => {
    it('should be disabled when no pipeline is selected', async () => {
      renderCreateRunForm({ existingPipeline: undefined, existingPipelineVersion: undefined });
      // switch to recurring mode
      const recurringSwitcher = screen.getByLabelText('Recurring');
      fireEvent.click(recurringSwitcher);

      const checkbox = screen.getByRole('checkbox', {
        name: 'Always use the latest pipeline version',
      });
      expect(checkbox).toHaveAttribute('aria-disabled', 'true');
      fireEvent.click(checkbox);
      expect(checkbox).not.toBeChecked();
    });

    it('should be hidden and version selector should be required in one-off run mode', async () => {
      renderCreateRunForm();
      // make sure in one-off mode
      const oneOffSwitcher = screen.getByLabelText('One-off');
      fireEvent.click(oneOffSwitcher);
      // Verify checkbox is not rendered (hidden)
      const checkboxes = screen.queryAllByLabelText('Always use the latest pipeline version');
      expect(checkboxes.length).toBe(0);
      // verify version selector is enabled and required
      const chooseBtn = document.getElementById('choosePipelineVersionBtn');
      expect(chooseBtn.disabled).toBe(false);
      const actualInput = screen.getByTestId('pipeline-version-input-field');
      expect(actualInput.hasAttribute('required')).toBe(true);
    });

    it('should make version selector required if checkbox is unchecked in recurring run', async () => {
      renderCreateRunForm();
      // switch to recurring mode
      const recurringSwitcher = screen.getByLabelText('Recurring');
      fireEvent.click(recurringSwitcher);

      // make sure the checkbox is unchecked
      const checkbox = screen.getByRole('checkbox', {
        name: 'Always use the latest pipeline version',
      });
      expect(checkbox).not.toBeChecked();

      // verify the version selector is enabled and required
      const chooseBtn = document.getElementById('choosePipelineVersionBtn');
      expect(chooseBtn.disabled).toBe(false);
      const actualInput = screen.getByTestId('pipeline-version-input-field');
      expect(actualInput.hasAttribute('required')).toBe(true);
    });

    it('should be checkable in recurring run mode. The default state is unchecked.', async () => {
      renderCreateRunForm();

      // Switch to recurring mode
      const recurringSwitcher = screen.getByLabelText('Recurring');
      fireEvent.click(recurringSwitcher);

      // verify the checkbox is enabled in recurring run mode
      const checkbox = screen.getByRole('checkbox', {
        name: 'Always use the latest pipeline version',
      });
      expect(checkbox).not.toHaveAttribute('aria-disabled', 'true');

      // verify the checkbox is unchecked by default
      expect(checkbox).not.toBeChecked();

      // verify the checkbox is checkable
      fireEvent.click(checkbox);
      expect(checkbox).toBeChecked();

      // verify version selector is not required when checkbox is enabled
      await waitFor(() => {
        const actualInput = screen.getByTestId('pipeline-version-input-field');
        expect(actualInput.hasAttribute('required')).toBe(false);
      });
    });

    it('should clear version selection and disable version selector when checked', async () => {
      const getPipelineSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipeline');
      getPipelineSpy.mockResolvedValue(ORIGINAL_TEST_PIPELINE);
      const getPipelineVersionSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipelineVersion');
      getPipelineVersionSpy.mockResolvedValue(ORIGINAL_TEST_PIPELINE_VERSION);

      renderCreateRunForm();
      // switch to recurring mode
      const recurringSwitcher = screen.getByLabelText('Recurring');
      fireEvent.click(recurringSwitcher);

      // Verify version is initially set
      await screen.findByDisplayValue(ORIGINAL_TEST_PIPELINE_VERSION_NAME);

      // Find and check the "Always Use Latest" checkbox
      const alwaysUseLatestCheckbox = screen.getByRole('checkbox', {
        name: 'Always use the latest pipeline version',
      });
      fireEvent.click(alwaysUseLatestCheckbox);

      // Verify version selection is cleared
      const versionSelectorInput = screen.getByTestId('pipeline-version-input-field');
      expect(versionSelectorInput).toBeTruthy();
      await waitFor(() => {
        expect(screen.queryByDisplayValue(ORIGINAL_TEST_PIPELINE_VERSION_NAME)).toBeNull();
      });

      // Verify choose button is disabled
      const chooseBtn = document.getElementById('choosePipelineVersionBtn');
      expect(chooseBtn.disabled).toBe(true);
    });

    it('should keep the version selection blank while latest-version mode is enabled', async () => {
      const { rerender } = renderCreateRunForm();

      fireEvent.click(screen.getByLabelText('Recurring'));
      fireEvent.click(
        screen.getByRole('checkbox', { name: 'Always use the latest pipeline version' }),
      );

      await waitFor(() => {
        expect(screen.queryByDisplayValue(ORIGINAL_TEST_PIPELINE_VERSION_NAME)).toBeNull();
      });

      rerender(
        buildCreateRunFormElement({
          existingPipelineVersion: OTHER_TEST_PIPELINE_VERSION,
          templateString: v2LWYamlTemplateString,
        }),
      );

      await waitFor(() => {
        expect(screen.queryByDisplayValue(OTHER_TEST_PIPELINE_VERSION_NAME)).toBeNull();
      });
    });

    it('should submit correct payload with only pipeline_id when checked', async () => {
      const getPipelineSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipeline');
      getPipelineSpy.mockResolvedValue(ORIGINAL_TEST_PIPELINE);
      const getPipelineVersionSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipelineVersion');
      getPipelineVersionSpy.mockResolvedValue(ORIGINAL_TEST_PIPELINE_VERSION);
      const createRecurringRunSpy = vi.spyOn(Apis.recurringRunServiceApi, 'createRecurringRun');
      createRecurringRunSpy.mockResolvedValue(API_UI_CREATED_NEW_RECURRING_RUN_DETAILS);

      renderCreateRunForm();
      // switch to recurring mode
      const recurringSwitcher = screen.getByLabelText('Recurring');
      fireEvent.click(recurringSwitcher);

      // Find and check the "Always Use Latest" checkbox
      const checkbox = screen.getByRole('checkbox', {
        name: 'Always use the latest pipeline version',
      });
      fireEvent.click(checkbox);

      // Click start button
      const startButton = await screen.findByRole('button', {
        name: /^(Start|Create recurring run)$/,
        exact: true,
      });
      fireEvent.click(startButton);

      // Verify API call contains only pipeline_id
      await waitFor(() => {
        expect(createRecurringRunSpy).toHaveBeenCalledWith(
          expect.objectContaining({
            pipeline_version_reference: {
              pipeline_id: ORIGINAL_TEST_PIPELINE_ID,
            },
          }),
        );
      });

      // Verify API call does not contain pipeline_version_id
      await waitFor(() => {
        expect(createRecurringRunSpy).not.toHaveBeenCalledWith(
          expect.objectContaining({
            pipeline_version_reference: expect.objectContaining({
              pipeline_version_id: expect.anything(),
            }),
          }),
        );
      });
    });

    it('should submit full version info when unchecked', async () => {
      vi.resetAllMocks();
      const getPipelineSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipeline');
      getPipelineSpy.mockResolvedValue(ORIGINAL_TEST_PIPELINE);
      const getPipelineVersionSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'getPipelineVersion');
      getPipelineVersionSpy.mockResolvedValue(ORIGINAL_TEST_PIPELINE_VERSION);
      const createRecurringRunSpy = vi.spyOn(Apis.recurringRunServiceApi, 'createRecurringRun');
      createRecurringRunSpy.mockResolvedValue(API_UI_CREATED_NEW_RECURRING_RUN_DETAILS);

      renderCreateRunForm();
      // switch to recurring mode
      const recurringSwitcher = screen.getByLabelText('Recurring');
      fireEvent.click(recurringSwitcher);

      // make sure the checkbox is unchecked
      const checkbox = screen.getByRole('checkbox', {
        name: 'Always use the latest pipeline version',
      });
      expect(checkbox).not.toBeChecked();

      // Click start button
      const startButton = await screen.findByRole('button', {
        name: /^(Start|Create recurring run)$/,
        exact: true,
      });
      await waitFor(() => {
        expect(startButton.closest('button')?.disabled).toEqual(false);
      });

      fireEvent.click(startButton);

      // Verify API call contains both pipeline_id and pipeline_version_id
      await waitFor(
        () => {
          expect(createRecurringRunSpy).toHaveBeenCalledWith(
            expect.objectContaining({
              pipeline_version_reference: {
                pipeline_id: ORIGINAL_TEST_PIPELINE_ID,
                pipeline_version_id: ORIGINAL_TEST_PIPELINE_VERSION_ID,
              },
            }),
          );
        },
        { timeout: 3000 },
      );
    });
  });
});
