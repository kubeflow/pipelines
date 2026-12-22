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

import { ResponseError } from 'src/apisv2/pipeline';
import * as React from 'react';
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { vi } from 'vitest';
import { NewPipelineVersion } from './NewPipelineVersion';
import { flushPromisesInAct, invokeAndFlush } from 'src/TestUtils';
import { PageProps } from './Page';
import { Apis } from 'src/lib/Apis';
import { RoutePage, RouteParams, QUERY_PARAMS } from 'src/components/Router';

// Exposes protected drop handlers for testing (JSDOM lacks DataTransfer/FileList support).
class TestNewPipelineVersion extends NewPipelineVersion {
  public simulateDrop(files: File[]): void {
    this._onDropForTest(files);
  }
  public simulateDropRejected(): void {
    (this as any)._onDropRejected();
  }
}

describe('NewPipelineVersion', () => {
  let renderResult: ReturnType<typeof render> | null = null;
  // Ref is used ONLY for file drop simulation.
  // JSDOM lacks DataTransfer/FileList support needed by react-dropzone,
  // so we call the component's _onDrop handler directly for file upload tests.
  let componentRef: React.RefObject<TestNewPipelineVersion> | null = null;

  const navigateSpy = vi.fn();
  const updateBannerSpy = vi.fn();
  const updateDialogSpy = vi.fn();
  const updateSnackbarSpy = vi.fn();
  const updateToolbarSpy = vi.fn();

  let getPipelineSpy: ReturnType<typeof vi.spyOn>;
  let createPipelineSpy: ReturnType<typeof vi.spyOn>;
  let createPipelineVersionSpy: ReturnType<typeof vi.spyOn>;
  let listPipelineVersionsSpy: ReturnType<typeof vi.spyOn>;
  let uploadPipelineSpy: ReturnType<typeof vi.spyOn>;

  const MOCK_PIPELINE = {
    pipeline_id: 'original-run-pipeline-id',
    display_name: 'original mock pipeline name',
  };

  const MOCK_PIPELINE_VERSION = {
    pipeline_version_id: 'original-run-pipeline-version-id',
    display_name: 'original mock pipeline version name',
    description: 'original mock pipeline version description',
    pipeline_id: 'original-run-pipeline-id',
  };

  function generateProps(search: string = ''): PageProps {
    return {
      navigate: navigateSpy,
      location: {
        pathname: RoutePage.NEW_PIPELINE_VERSION,
        search,
      } as any,
      params: {},
      toolbarProps: {} as any,
      updateBanner: updateBannerSpy,
      updateDialog: updateDialogSpy,
      updateSnackbar: updateSnackbarSpy,
      updateToolbar: updateToolbarSpy,
    } as PageProps;
  }

  async function renderNewPipelineVersion(
    search: string = '',
    propsPatch: Partial<PageProps & { buildInfo?: any; namespace?: string }> = {},
    { withRef = false } = {},
  ): Promise<void> {
    const props = { ...generateProps(search), ...propsPatch } as PageProps;
    if (withRef) {
      componentRef = React.createRef<TestNewPipelineVersion>();
      renderResult = render(<TestNewPipelineVersion ref={componentRef} {...props} />);
    } else {
      renderResult = render(<NewPipelineVersion {...props} />);
    }
    await flushPromisesInAct();
  }

  /**
   * Simulate a file drop by calling the component's _onDrop handler directly.
   * This is necessary because JSDOM does not implement DataTransfer or FileList,
   * which react-dropzone requires for drop/input events to work.
   */
  async function simulateFileDrop(files: File[]): Promise<void> {
    if (!componentRef?.current) {
      throw new Error('componentRef not available — did you forget { withRef: true }?');
    }
    await invokeAndFlush(() => {
      componentRef!.current!.simulateDrop(files);
    });
  }

  beforeEach(() => {
    vi.clearAllMocks();
    getPipelineSpy = vi
      .spyOn(Apis.pipelineServiceApiV2, 'getPipeline')
      .mockResolvedValue(MOCK_PIPELINE as any);
    createPipelineVersionSpy = vi
      .spyOn(Apis.pipelineServiceApiV2, 'createPipelineVersion')
      .mockResolvedValue(MOCK_PIPELINE_VERSION as any);
    createPipelineSpy = vi
      .spyOn(Apis.pipelineServiceApiV2, 'createPipeline')
      .mockResolvedValue(MOCK_PIPELINE as any);
    listPipelineVersionsSpy = vi
      .spyOn(Apis.pipelineServiceApiV2, 'listPipelineVersions')
      .mockResolvedValue({ pipeline_versions: [MOCK_PIPELINE_VERSION] } as any);
    uploadPipelineSpy = vi.spyOn(Apis, 'uploadPipelineV2').mockResolvedValue(MOCK_PIPELINE as any);
  });

  afterEach(async () => {
    renderResult?.unmount();
    renderResult = null;
    componentRef = null;
    vi.restoreAllMocks();
  });

  // New pipeline version page has two functionalities: creating a pipeline and creating a version under an existing pipeline.
  // Our tests are divided into 3 parts: switching between creating pipeline or creating version; test pipeline creation; test pipeline version creation.

  describe('switching between creating pipeline and creating pipeline version', () => {
    it('creates pipeline is default when landing from pipeline list page', async () => {
      await renderNewPipelineVersion();

      // When landing from pipeline list page, the default is to create pipeline
      expect(screen.getByLabelText(/^Create a new pipeline$/)).toBeChecked();

      // Switch to create pipeline version
      await userEvent.click(
        screen.getByLabelText(/^Create a new pipeline version under an existing pipeline$/),
      );
      await waitFor(() =>
        expect(
          screen.getByLabelText(/^Create a new pipeline version under an existing pipeline$/),
        ).toBeChecked(),
      );

      // Switch back
      await userEvent.click(screen.getByLabelText(/^Create a new pipeline$/));
      await waitFor(() => expect(screen.getByLabelText(/^Create a new pipeline$/)).toBeChecked());
    });

    it('creates pipeline version is default when landing from pipeline details page', async () => {
      await renderNewPipelineVersion(`?${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.pipeline_id}`);

      // When landing from pipeline details page, the default is to create pipeline version
      expect(
        screen.getByLabelText(/^Create a new pipeline version under an existing pipeline$/),
      ).toBeChecked();

      // Switch to create pipeline
      await userEvent.click(screen.getByLabelText(/^Create a new pipeline$/));
      await waitFor(() => expect(screen.getByLabelText(/^Create a new pipeline$/)).toBeChecked());

      // Switch back
      await userEvent.click(
        screen.getByLabelText(/^Create a new pipeline version under an existing pipeline$/),
      );
      await waitFor(() =>
        expect(
          screen.getByLabelText(/^Create a new pipeline version under an existing pipeline$/),
        ).toBeChecked(),
      );
    });
  });

  describe('creating version under an existing pipeline', () => {
    async function renderExistingPipeline({ withRef = false } = {}): Promise<void> {
      await renderNewPipelineVersion(
        `?${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.pipeline_id}`,
        {},
        { withRef },
      );
      await waitFor(() => expect(getPipelineSpy).toHaveBeenCalledWith(MOCK_PIPELINE.pipeline_id));
    }

    it('does not include any action buttons in the toolbar', async () => {
      await renderExistingPipeline();

      expect(updateToolbarSpy).toHaveBeenLastCalledWith({
        actions: {},
        breadcrumbs: [{ displayName: 'Pipeline Versions', href: '/pipeline_versions/new' }],
        pageTitle: 'New Pipeline',
      });
      expect(getPipelineSpy).toHaveBeenCalledWith(MOCK_PIPELINE.pipeline_id);
    });

    it('allows updating pipeline version name', async () => {
      await renderExistingPipeline();

      const input = screen.getByLabelText(/Pipeline Version Name/);
      fireEvent.change(input, { target: { value: 'version name' } });

      await waitFor(() => expect(input).toHaveValue('version name'));
      expect(getPipelineSpy).toHaveBeenCalledWith(MOCK_PIPELINE.pipeline_id);
    });

    it('allows updating pipeline version description', async () => {
      await renderExistingPipeline();

      const input = screen.getByLabelText(/Pipeline Version Description/);
      fireEvent.change(input, { target: { value: 'some description' } });

      await waitFor(() => expect(input).toHaveValue('some description'));
      expect(getPipelineSpy).toHaveBeenCalledWith(MOCK_PIPELINE.pipeline_id);
    });

    it('allows updating package url', async () => {
      await renderExistingPipeline();

      const input = screen.getByLabelText(/Package Url/);
      fireEvent.change(input, { target: { value: 'https://dummy' } });

      await waitFor(() => expect(input).toHaveValue('https://dummy'));
      expect(getPipelineSpy).toHaveBeenCalledWith(MOCK_PIPELINE.pipeline_id);
    });

    it('allows updating code source', async () => {
      await renderExistingPipeline();

      const input = screen.getByLabelText(/Code Source/);
      fireEvent.change(input, { target: { value: 'https://dummy' } });

      await waitFor(() => expect(input).toHaveValue('https://dummy'));
      expect(getPipelineSpy).toHaveBeenCalledWith(MOCK_PIPELINE.pipeline_id);
    });

    it('preserves pipeline version name when a file drop is rejected', async () => {
      await renderExistingPipeline({ withRef: true });

      // Set a custom version name
      const versionNameInput = screen.getByLabelText(/Pipeline Version Name/);
      fireEvent.change(versionNameInput, { target: { value: 'my-custom-version-name' } });
      await waitFor(() => expect(versionNameInput).toHaveValue('my-custom-version-name'));

      // Simulate a rejected drop (JSDOM workaround — same as file drop tests)
      await invokeAndFlush(() => {
        componentRef!.current!.simulateDropRejected();
      });

      // Version name must NOT be cleared
      expect(versionNameInput).toHaveValue('my-custom-version-name');

      // Snackbar was shown to notify the user
      expect(updateSnackbarSpy).toHaveBeenCalledWith(
        expect.objectContaining({ open: true, autoHideDuration: 5000 }),
      );
    });

    it("sends a request to create a version when 'Create' is clicked", async () => {
      await renderExistingPipeline();

      const versionNameInput = screen.getByLabelText(/Pipeline Version Name/);
      fireEvent.change(versionNameInput, { target: { value: 'test version name' } });

      const descInput = screen.getByLabelText(/Pipeline Version Description/);
      fireEvent.change(descInput, { target: { value: 'some description' } });

      const urlInput = screen.getByLabelText(/Package Url/);
      fireEvent.change(urlInput, { target: { value: 'https://dummy_package_url' } });

      await userEvent.click(screen.getByRole('button', { name: 'Create' }));
      await waitFor(() => expect(createPipelineVersionSpy).toHaveBeenCalledTimes(1));

      expect(createPipelineVersionSpy).toHaveBeenLastCalledWith('original-run-pipeline-id', {
        pipeline_id: 'original-run-pipeline-id',
        name: 'test version name',
        display_name: '',
        description: 'some description',
        package_url: {
          pipeline_url: 'https://dummy_package_url',
        },
      });
    });

    it('sends code_source_url when creating a version from file upload', async () => {
      const uploadVersionSpy = vi
        .spyOn(Apis, 'uploadPipelineVersionV2')
        .mockResolvedValue(MOCK_PIPELINE_VERSION as any);

      await renderExistingPipeline({ withRef: true });

      const versionNameInput = screen.getByLabelText(/Pipeline Version Name/);
      fireEvent.change(versionNameInput, { target: { value: 'test version name' } });

      await userEvent.click(screen.getByLabelText(/Upload a file/i));

      const file = new File(['file contents'], 'pipeline.yaml', { type: 'text/plain' });
      await simulateFileDrop([file]);

      const codeSourceInput = screen.getByLabelText(/Code Source/);
      fireEvent.change(codeSourceInput, { target: { value: 'https://github.com/example/repo' } });

      await userEvent.click(screen.getByRole('button', { name: 'Create' }));
      await waitFor(() => expect(uploadVersionSpy).toHaveBeenCalledTimes(1));

      expect(uploadVersionSpy).toHaveBeenLastCalledWith(
        'test version name',
        '',
        'original-run-pipeline-id',
        file,
        '',
        'https://github.com/example/repo',
      );
    });

    it('sends code_source_url when creating a version from URL with code source filled', async () => {
      await renderExistingPipeline();

      const versionNameInput = screen.getByLabelText(/Pipeline Version Name/);
      fireEvent.change(versionNameInput, { target: { value: 'test version name' } });

      const urlInput = screen.getByLabelText(/Package Url/);
      fireEvent.change(urlInput, { target: { value: 'https://dummy_package_url' } });

      const codeSourceInput = screen.getByLabelText(/Code Source/);
      fireEvent.change(codeSourceInput, { target: { value: 'https://github.com/example/repo' } });

      await userEvent.click(screen.getByRole('button', { name: 'Create' }));
      await waitFor(() => expect(createPipelineVersionSpy).toHaveBeenCalledTimes(1));

      expect(createPipelineVersionSpy).toHaveBeenLastCalledWith('original-run-pipeline-id', {
        pipeline_id: 'original-run-pipeline-id',
        name: 'test version name',
        display_name: '',
        description: '',
        package_url: {
          pipeline_url: 'https://dummy_package_url',
        },
        code_source_url: 'https://github.com/example/repo',
      });
    });
  });

  describe('creating new pipeline', () => {
    it('renders the new pipeline page', async () => {
      await renderNewPipelineVersion();
      expect(
        screen.getByText(/Must specify either package url\s+or file in \.yaml/),
      ).toBeInTheDocument();
      expect(screen.getByRole('button', { name: 'Create' })).toBeDisabled();
    });

    it('switches between import methods', async () => {
      await renderNewPipelineVersion();

      // Import method is URL by default
      expect(screen.getByLabelText(/Import by url/i)).toBeChecked();

      // Click to import by local
      await userEvent.click(screen.getByLabelText(/Upload a file/i));
      await waitFor(() => expect(screen.getByLabelText(/Upload a file/i)).toBeChecked());

      // Click back to URL
      await userEvent.click(screen.getByLabelText(/Import by url/i));
      await waitFor(() => expect(screen.getByLabelText(/Import by url/i)).toBeChecked());
    });

    it('creates pipeline from url in single user mode', async () => {
      await renderNewPipelineVersion('', { buildInfo: { apiServerMultiUser: false } });

      fireEvent.change(screen.getByLabelText(/Pipeline Name/), {
        target: { value: 'test pipeline name' },
      });
      fireEvent.change(screen.getByLabelText(/Pipeline Description/), {
        target: { value: 'test pipeline description' },
      });
      fireEvent.change(screen.getByLabelText(/Package Url/), {
        target: { value: 'https://dummy_package_url' },
      });

      await userEvent.click(screen.getByRole('button', { name: 'Create' }));
      await waitFor(() => expect(createPipelineSpy).toHaveBeenCalledTimes(1));

      expect(screen.getByLabelText(/^Create a new pipeline$/)).toBeChecked();
      expect(screen.getByLabelText(/Import by url/i)).toBeChecked();
      expect(createPipelineSpy).toHaveBeenLastCalledWith({
        description: 'test pipeline description',
        name: 'test pipeline name',
        display_name: 'test pipeline name',
      });
    });

    it('creates the default version under the pipeline returned by a URL import', async () => {
      createPipelineSpy.mockResolvedValue({ pipeline_id: 'created-pipeline-id' } as any);
      createPipelineVersionSpy.mockResolvedValue({
        pipeline_id: 'created-pipeline-id',
        pipeline_version_id: 'created-version-id',
        display_name: 'v1',
      } as any);
      await renderNewPipelineVersion('', { buildInfo: { apiServerMultiUser: false } });
      fireEvent.change(screen.getByLabelText(/Pipeline Name/), {
        target: { value: 'test pipeline name' },
      });
      fireEvent.change(screen.getByLabelText(/Package Url/), {
        target: { value: 'https://dummy_package_url' },
      });

      await userEvent.click(screen.getByRole('button', { name: 'Create' }));
      await waitFor(() => expect(navigateSpy).toHaveBeenCalled());

      expect(createPipelineVersionSpy).toHaveBeenCalledTimes(1);
      const [pathPipelineId, body] = createPipelineVersionSpy.mock.calls[0];
      expect(pathPipelineId).toBe('created-pipeline-id');
      expect(body).toEqual(
        expect.objectContaining({
          pipeline_id: 'created-pipeline-id',
          package_url: { pipeline_url: 'https://dummy_package_url' },
        }),
      );
      expect(navigateSpy).toHaveBeenLastCalledWith(
        RoutePage.PIPELINE_DETAILS.replace(
          ':' + RouteParams.pipelineId,
          'created-pipeline-id',
        ).replace(':' + RouteParams.pipelineVersionId, 'created-version-id'),
      );
    });

    describe('upload visibility', () => {
      const multiUserProps = { namespace: 'ns', buildInfo: { apiServerMultiUser: true } };

      function fillUrlImport(): void {
        fireEvent.change(screen.getByLabelText(/Pipeline Name/), {
          target: { value: 'test pipeline name' },
        });
        fireEvent.change(screen.getByLabelText(/Package Url/), {
          target: { value: 'https://dummy_package_url' },
        });
      }

      async function createAndGetRequest() {
        await userEvent.click(screen.getByRole('button', { name: 'Create' }));
        await waitFor(() => expect(createPipelineSpy).toHaveBeenCalledTimes(1));
        return createPipelineSpy.mock.calls[0][0];
      }

      it('keeps Shared after switching to a new version and back', async () => {
        await renderNewPipelineVersion('', multiUserProps);
        await userEvent.click(screen.getByLabelText(/^Shared$/));
        await userEvent.click(
          screen.getByLabelText('Create a new pipeline version under an existing pipeline'),
        );
        await userEvent.click(screen.getByLabelText(/^Create a new pipeline$/));

        expect(screen.getByLabelText(/^Shared$/)).toBeChecked();
        expect(screen.getByLabelText(/^Private$/)).not.toBeChecked();
        fillUrlImport();
        expect((await createAndGetRequest()).namespace).toBeUndefined();
      });

      it('uploads into the namespace when Private is chosen again after a mode switch', async () => {
        await renderNewPipelineVersion('', multiUserProps);
        await userEvent.click(screen.getByLabelText(/^Shared$/));
        await userEvent.click(
          screen.getByLabelText('Create a new pipeline version under an existing pipeline'),
        );
        await userEvent.click(screen.getByLabelText(/^Create a new pipeline$/));
        await userEvent.click(screen.getByLabelText(/^Private$/));
        fillUrlImport();

        expect((await createAndGetRequest()).namespace).toBe('ns');
      });

      it('creates a private pipeline when build info loads after the page', async () => {
        await renderNewPipelineVersion('', { namespace: 'ns', buildInfo: undefined });
        renderResult!.rerender(
          <NewPipelineVersion {...(generateProps('') as any)} {...multiUserProps} />,
        );
        expect(screen.getByLabelText(/^Private$/)).toBeChecked();
        fillUrlImport();

        expect((await createAndGetRequest()).namespace).toBe('ns');
      });

      function updateContext(namespace?: string, apiServerMultiUser = true) {
        renderResult!.rerender(
          <NewPipelineVersion
            {...generateProps()}
            buildInfo={{ apiServerMultiUser }}
            namespace={namespace}
          />,
        );
      }

      it('blocks URL creation while the server mode is unknown, then allows single-user creation', async () => {
        await renderNewPipelineVersion();
        fillUrlImport();
        const create = screen.getByRole('button', { name: 'Create' });
        fireEvent.click(create);
        expect(createPipelineSpy).not.toHaveBeenCalled();
        expect(create).toBeDisabled();
        updateContext(undefined, false);
        expect((await createAndGetRequest()).namespace).toBeUndefined();
      });

      it('does not publish a filled URL import globally when multi-user mode arrives first', async () => {
        await renderNewPipelineVersion();
        fillUrlImport();
        updateContext();
        expect(screen.getByLabelText(/^Private$/)).toBeChecked();
        const create = screen.getByRole('button', { name: 'Create' });
        fireEvent.click(create);
        expect(createPipelineSpy).not.toHaveBeenCalled();
        expect(create).toBeDisabled();
        expect(screen.getByText(/Select a namespace before creating/)).toBeVisible();
      });

      it('unblocks a filled private upload when the namespace arrives without another edit', async () => {
        await renderNewPipelineVersion('', { buildInfo: multiUserProps.buildInfo });
        fillUrlImport();
        expect(screen.getByRole('button', { name: 'Create' })).toBeDisabled();
        updateContext('resolved');
        expect(screen.queryByText(/Select a namespace before creating/)).toBeNull();
        expect((await createAndGetRequest()).namespace).toBe('resolved');
      });

      it('rechecks grants when a consumer becomes the owner and when it switches back', async () => {
        await renderNewPipelineVersion('', multiUserProps);
        fillUrlImport();
        await userEvent.type(screen.getByLabelText(/Share with namespaces/), 'team-a{enter}');
        updateContext('team-a');
        const create = screen.getByRole('button', { name: 'Create' });
        fireEvent.click(create);
        expect(createPipelineSpy).not.toHaveBeenCalled();
        expect(create).toBeDisabled();
        updateContext('ns');
        expect(await createAndGetRequest()).toMatchObject({
          namespace: 'ns',
          sharing: { namespaces: ['team-a'] },
        });
      });

      it('guards a file submission queued as the namespace disappears', async () => {
        await renderNewPipelineVersion('', multiUserProps, { withRef: true });
        await userEvent.click(screen.getByLabelText(/Upload a file/i));
        await simulateFileDrop([new File(['pipeline'], 'pipeline.yaml')]);
        const create = screen.getByRole('button', { name: 'Create' });
        expect(create).toBeEnabled();
        act(() => {
          renderResult!.rerender(
            <TestNewPipelineVersion
              ref={componentRef}
              {...generateProps()}
              buildInfo={multiUserProps.buildInfo}
            />,
          );
          fireEvent.click(create);
        });
        await flushPromisesInAct();
        expect(uploadPipelineSpy).not.toHaveBeenCalled();
        expect(create).toBeDisabled();
        await userEvent.click(screen.getByLabelText(/^Shared$/));
        expect(create).toBeEnabled();
      });

      it('blocks a private upload until a namespace is selected', async () => {
        await renderNewPipelineVersion('', { buildInfo: { apiServerMultiUser: true } });
        fillUrlImport();

        expect(screen.getByRole('button', { name: 'Create' })).toBeDisabled();
        expect(
          screen.getByText(/Select a namespace before creating a private pipeline/),
        ).toBeVisible();

        await userEvent.click(screen.getByLabelText(/^Shared$/));
        expect((await createAndGetRequest()).namespace).toBeUndefined();
      });
    });

    describe('sharing on upload', () => {
      const multiUserProps = { namespace: 'ns', buildInfo: { apiServerMultiUser: true } };

      async function addSharedNamespace(name: string): Promise<void> {
        await userEvent.type(screen.getByLabelText(/Share with namespaces/), `${name}{enter}`);
      }

      it('uploads a private pipeline file with the shared namespaces', async () => {
        await renderNewPipelineVersion('', multiUserProps, { withRef: true });
        await userEvent.click(screen.getByLabelText(/Upload a file/i));
        fireEvent.change(screen.getByLabelText(/Pipeline Name/), {
          target: { value: 'test pipeline name' },
        });
        const file = new File(['file contents'], 'file_name', { type: 'text/plain' });
        await simulateFileDrop([file]);
        await addSharedNamespace('team-a, team-b');
        await addSharedNamespace('team-a');

        await userEvent.click(screen.getByRole('button', { name: 'Create' }));
        await waitFor(() => expect(uploadPipelineSpy).toHaveBeenCalled());

        expect(uploadPipelineSpy).toHaveBeenLastCalledWith(
          'test pipeline name',
          '',
          '',
          file,
          'ns',
          undefined,
          ['team-a', 'team-b'],
        );
      });

      it('displays the server reason when URL creation fails', async () => {
        const content = 'Sharing is unsupported by this pipeline store';
        createPipelineSpy.mockRejectedValue(
          new ResponseError(
            new Response(JSON.stringify({ message: content }), { status: 400 }),
            'Bad Request',
          ),
        );
        await renderNewPipelineVersion('', multiUserProps);
        fireEvent.change(screen.getByLabelText(/Pipeline Name/), {
          target: { value: 'test pipeline name' },
        });
        fireEvent.change(screen.getByLabelText(/Package Url/), {
          target: { value: 'https://dummy_package_url' },
        });
        await addSharedNamespace('team-a');

        await userEvent.click(screen.getByRole('button', { name: 'Create' }));
        await waitFor(() => expect(createPipelineSpy).toHaveBeenCalledTimes(1));

        await waitFor(() =>
          expect(updateDialogSpy).toHaveBeenCalledWith(expect.objectContaining({ content })),
        );
        expect(createPipelineVersionSpy).not.toHaveBeenCalled();
      });

      it('creates a private pipeline from url with sharing', async () => {
        await renderNewPipelineVersion('', multiUserProps);
        fireEvent.change(screen.getByLabelText(/Pipeline Name/), {
          target: { value: 'test pipeline name' },
        });
        fireEvent.change(screen.getByLabelText(/Package Url/), {
          target: { value: 'https://dummy_package_url' },
        });
        await addSharedNamespace('team-a');

        await userEvent.click(screen.getByRole('button', { name: 'Create' }));
        await waitFor(() => expect(createPipelineSpy).toHaveBeenCalledTimes(1));

        expect(createPipelineSpy).toHaveBeenLastCalledWith(
          expect.objectContaining({ namespace: 'ns', sharing: { namespaces: ['team-a'] } }),
        );
        await waitFor(() =>
          expect(navigateSpy).toHaveBeenCalledWith(
            RoutePage.PIPELINE_DETAILS.replace(
              ':' + RouteParams.pipelineId,
              MOCK_PIPELINE.pipeline_id,
            ).replace(
              ':' + RouteParams.pipelineVersionId,
              MOCK_PIPELINE_VERSION.pipeline_version_id,
            ),
          ),
        );
        expect(createPipelineVersionSpy).toHaveBeenCalledWith(
          MOCK_PIPELINE.pipeline_id,
          expect.objectContaining({ pipeline_id: MOCK_PIPELINE.pipeline_id }),
        );
      });

      it('blocks creation when a shared namespace is invalid', async () => {
        await renderNewPipelineVersion('', multiUserProps);
        fireEvent.change(screen.getByLabelText(/Pipeline Name/), {
          target: { value: 'test pipeline name' },
        });
        fireEvent.change(screen.getByLabelText(/Package Url/), {
          target: { value: 'https://dummy_package_url' },
        });
        await addSharedNamespace('ns');

        expect(screen.getByRole('button', { name: 'Create' })).toBeDisabled();
        expect(screen.getAllByText(/"ns" owns this pipeline already/).length).toBeGreaterThan(0);
      });

      it('hides the input for shared pipelines, new versions and single user mode', async () => {
        await renderNewPipelineVersion('', multiUserProps);
        expect(screen.getByLabelText(/Share with namespaces/)).toBeInTheDocument();

        await userEvent.click(screen.getByLabelText(/^Shared$/));
        expect(screen.queryByLabelText(/Share with namespaces/)).toBeNull();

        await userEvent.click(
          screen.getByLabelText('Create a new pipeline version under an existing pipeline'),
        );
        expect(screen.queryByLabelText(/Share with namespaces/)).toBeNull();

        renderResult?.unmount();
        await renderNewPipelineVersion('', { buildInfo: { apiServerMultiUser: false } });
        expect(screen.queryByLabelText(/Share with namespaces/)).toBeNull();
      });

      it('does not send namespaces entered before switching to a shared pipeline', async () => {
        await renderNewPipelineVersion('', multiUserProps);
        fireEvent.change(screen.getByLabelText(/Pipeline Name/), {
          target: { value: 'test pipeline name' },
        });
        fireEvent.change(screen.getByLabelText(/Package Url/), {
          target: { value: 'https://dummy_package_url' },
        });
        await addSharedNamespace('team-a');
        await userEvent.click(screen.getByLabelText(/^Shared$/));

        await userEvent.click(screen.getByRole('button', { name: 'Create' }));
        await waitFor(() => expect(createPipelineSpy).toHaveBeenCalledTimes(1));

        expect(createPipelineSpy.mock.calls[0][0].sharing).toBeUndefined();
        expect(createPipelineSpy.mock.calls[0][0].namespace).toBeUndefined();
      });
    });

    it('creates private pipeline from url in multi user mode', async () => {
      await renderNewPipelineVersion('', {
        namespace: 'ns',
        buildInfo: { apiServerMultiUser: true },
      });

      fireEvent.change(screen.getByLabelText(/Pipeline Name/), {
        target: { value: 'test pipeline name' },
      });
      fireEvent.change(screen.getByLabelText(/Pipeline Description/), {
        target: { value: 'test pipeline description' },
      });
      fireEvent.change(screen.getByLabelText(/Package Url/), {
        target: { value: 'https://dummy_package_url' },
      });
      await userEvent.click(screen.getByRole('button', { name: 'Create' }));
      await waitFor(() => expect(createPipelineSpy).toHaveBeenCalledTimes(1));

      expect(screen.getByLabelText(/^Create a new pipeline$/)).toBeChecked();
      expect(screen.getByLabelText(/Import by url/i)).toBeChecked();
      expect(createPipelineSpy).toHaveBeenLastCalledWith({
        description: 'test pipeline description',
        name: 'test pipeline name',
        display_name: 'test pipeline name',
        namespace: 'ns',
      });
    });

    it('creates shared pipeline from url in multi user mode', async () => {
      await renderNewPipelineVersion('', {
        namespace: 'ns',
        buildInfo: { apiServerMultiUser: true },
      });

      fireEvent.change(screen.getByLabelText(/Pipeline Name/), {
        target: { value: 'test pipeline name' },
      });
      fireEvent.change(screen.getByLabelText(/Pipeline Description/), {
        target: { value: 'test pipeline description' },
      });
      fireEvent.change(screen.getByLabelText(/Package Url/), {
        target: { value: 'https://dummy_package_url' },
      });

      // Click "Shared" to set isPrivate to false
      const sharedRadio = screen.getByLabelText(/Shared/i);
      await userEvent.click(sharedRadio);

      await userEvent.click(screen.getByRole('button', { name: 'Create' }));
      await waitFor(() => expect(createPipelineSpy).toHaveBeenCalledTimes(1));

      expect(screen.getByLabelText(/^Create a new pipeline$/)).toBeChecked();
      expect(screen.getByLabelText(/Import by url/i)).toBeChecked();
      expect(createPipelineSpy).toHaveBeenLastCalledWith({
        description: 'test pipeline description',
        name: 'test pipeline name',
        display_name: 'test pipeline name',
      });
    }, 20000);

    it('creates pipeline from local file in single user mode', async () => {
      await renderNewPipelineVersion(
        '',
        { buildInfo: { apiServerMultiUser: false } },
        { withRef: true },
      );

      await userEvent.click(screen.getByLabelText(/Upload a file/i));
      fireEvent.change(screen.getByLabelText(/Pipeline Name/), {
        target: { value: 'test pipeline name' },
      });
      fireEvent.change(screen.getByLabelText(/Pipeline Description/), {
        target: { value: 'test pipeline description' },
      });

      const file = new File(['file contents'], 'file_name', { type: 'text/plain' });
      await simulateFileDrop([file]);

      await userEvent.click(screen.getByRole('button', { name: 'Create' }));

      await waitFor(() => expect(uploadPipelineSpy).toHaveBeenCalled());

      expect(screen.getByLabelText(/Upload a file/i)).toBeChecked();

      expect(uploadPipelineSpy).toHaveBeenLastCalledWith(
        'test pipeline name',
        '',
        'test pipeline description',
        file,
        undefined,
        undefined,
        [],
      );
    });

    it('creates private pipeline from local file in multi user mode', async () => {
      await renderNewPipelineVersion(
        '',
        {
          namespace: 'ns',
          buildInfo: { apiServerMultiUser: true },
        },
        { withRef: true },
      );

      await userEvent.click(screen.getByLabelText(/Upload a file/i));
      fireEvent.change(screen.getByLabelText(/Pipeline Name/), {
        target: { value: 'test pipeline name' },
      });
      fireEvent.change(screen.getByLabelText(/Pipeline Description/), {
        target: { value: 'test pipeline description' },
      });

      const file = new File(['file contents'], 'file_name', { type: 'text/plain' });
      await simulateFileDrop([file]);

      await userEvent.click(screen.getByRole('button', { name: 'Create' }));

      await waitFor(() => expect(uploadPipelineSpy).toHaveBeenCalled());

      expect(screen.getByLabelText(/Upload a file/i)).toBeChecked();

      expect(uploadPipelineSpy).toHaveBeenLastCalledWith(
        'test pipeline name',
        '',
        'test pipeline description',
        file,
        'ns',
        undefined,
        [],
      );
    });

    it('creates shared pipeline from local file in multi user mode', async () => {
      await renderNewPipelineVersion(
        '',
        {
          namespace: 'ns',
          buildInfo: { apiServerMultiUser: true },
        },
        { withRef: true },
      );

      await userEvent.click(screen.getByLabelText(/Upload a file/i));
      fireEvent.change(screen.getByLabelText(/Pipeline Name/), {
        target: { value: 'test pipeline name' },
      });
      fireEvent.change(screen.getByLabelText(/Pipeline Description/), {
        target: { value: 'test pipeline description' },
      });

      const file = new File(['file contents'], 'file_name', { type: 'text/plain' });
      await simulateFileDrop([file]);

      // Click "Shared" to set isPrivate to false
      const sharedRadio = screen.getByLabelText(/Shared/i);
      await userEvent.click(sharedRadio);

      await userEvent.click(screen.getByRole('button', { name: 'Create' }));

      await waitFor(() => expect(uploadPipelineSpy).toHaveBeenCalled());

      expect(screen.getByLabelText(/Upload a file/i)).toBeChecked();

      expect(uploadPipelineSpy).toHaveBeenLastCalledWith(
        'test pipeline name',
        '',
        'test pipeline description',
        file,
        undefined,
        undefined,
        [],
      );
    });

    it('creates pipeline from local file with code source url', async () => {
      await renderNewPipelineVersion(
        '',
        { buildInfo: { apiServerMultiUser: false } },
        { withRef: true },
      );

      await userEvent.click(screen.getByLabelText(/Upload a file/i));
      fireEvent.change(screen.getByLabelText(/Pipeline Name/), {
        target: { value: 'test pipeline name' },
      });
      fireEvent.change(screen.getByLabelText(/Pipeline Description/), {
        target: { value: 'test pipeline description' },
      });

      const file = new File(['file contents'], 'file_name', { type: 'text/plain' });
      await simulateFileDrop([file]);

      fireEvent.change(screen.getByLabelText(/Code Source/), {
        target: { value: 'https://github.com/example/repo' },
      });

      await userEvent.click(screen.getByRole('button', { name: 'Create' }));
      await waitFor(() => expect(uploadPipelineSpy).toHaveBeenCalled());

      expect(uploadPipelineSpy).toHaveBeenLastCalledWith(
        'test pipeline name',
        '',
        'test pipeline description',
        file,
        undefined,
        'https://github.com/example/repo',
        [],
      );
    });

    it('allows updating pipeline version name', async () => {
      await renderNewPipelineVersion(`?${QUERY_PARAMS.pipelineId}=${MOCK_PIPELINE.pipeline_id}`);
      const pipelineVersionNameInput = await screen.findByLabelText(/Pipeline Version Name/);
      fireEvent.change(pipelineVersionNameInput, { target: { value: 'new-pipeline-name' } });
      expect(pipelineVersionNameInput).toHaveValue('new-pipeline-name');
    });

    describe('kubernetes pipeline store', () => {
      beforeEach(() => {
        vi.spyOn(Apis.pipelineServiceApiV2, 'getPipeline').mockResolvedValue({
          name: 'test-pipeline',
        } as any);
      });

      it('shows pipeline display name field when pipeline store is kubernetes', async () => {
        await renderNewPipelineVersion('', { buildInfo: { pipelineStore: 'kubernetes' } });

        // Select the first radio button for "Create a new pipeline"
        const createNewPipelineBtn = screen.getByLabelText(/^Create a new pipeline$/);
        await userEvent.click(createNewPipelineBtn);

        // Pipeline display name field should be visible
        const pipelineDisplayNameInput = await screen.findByLabelText(/Pipeline Display Name/);
        expect(pipelineDisplayNameInput).toBeInTheDocument();

        // Pipeline name field should have Kubernetes object name label
        const pipelineNameInput = await screen.findByLabelText(
          /Pipeline Name \(Kubernetes object name\)/,
        );
        expect(pipelineNameInput).toBeInTheDocument();
      });

      it('shows pipeline version display name field when pipeline store is kubernetes', async () => {
        await renderNewPipelineVersion('', { buildInfo: { pipelineStore: 'kubernetes' } });

        // Select the second radio button for "Create a new pipeline version under an existing pipeline"
        const createVersionBtn = screen.getByLabelText(
          /^Create a new pipeline version under an existing pipeline$/,
        );
        await userEvent.click(createVersionBtn);

        // Pipeline version display name field should be visible
        const pipelineVersionDisplayNameInput = await screen.findByLabelText(
          /Pipeline Version Display Name/,
        );
        expect(pipelineVersionDisplayNameInput).toBeInTheDocument();

        // Pipeline version name field should have Kubernetes object name label
        const pipelineVersionNameInput = await screen.findByLabelText(
          /Pipeline Version Name \(Kubernetes object name\)/,
        );
        expect(pipelineVersionNameInput).toBeInTheDocument();
      });

      it('allows updating pipeline display name', async () => {
        await renderNewPipelineVersion('', { buildInfo: { pipelineStore: 'kubernetes' } });

        // Select the first radio button for "Create a new pipeline"
        const createNewPipelineBtn = screen.getByLabelText(/^Create a new pipeline$/);
        await userEvent.click(createNewPipelineBtn);

        // Update the display name
        const pipelineDisplayNameInput = await screen.findByLabelText(/Pipeline Display Name/);
        fireEvent.change(pipelineDisplayNameInput, {
          target: { value: 'Test Pipeline Display Name' },
        });
        expect(pipelineDisplayNameInput).toHaveValue('Test Pipeline Display Name');
      });

      it('allows updating pipeline version display name', async () => {
        await renderNewPipelineVersion('', { buildInfo: { pipelineStore: 'kubernetes' } });

        // Select the second radio button for "Create a new pipeline version under an existing pipeline"
        const createVersionBtn = screen.getByLabelText(
          /^Create a new pipeline version under an existing pipeline$/,
        );
        await userEvent.click(createVersionBtn);

        // Update the display name
        const pipelineVersionDisplayNameInput = await screen.findByLabelText(
          /Pipeline Version Display Name/,
        );
        fireEvent.change(pipelineVersionDisplayNameInput, {
          target: { value: 'Test Version Display Name' },
        });
        expect(pipelineVersionDisplayNameInput).toHaveValue('Test Version Display Name');
      });

      it('shows error message for invalid pipeline name', async () => {
        await renderNewPipelineVersion('', {
          buildInfo: { pipelineStore: 'kubernetes', apiServerMultiUser: false },
        });

        // Select the first radio button for "Create a new pipeline"
        const createNewPipelineBtn = screen.getByLabelText(/^Create a new pipeline$/);
        await userEvent.click(createNewPipelineBtn);

        // Select "Import by url" and enter a mock URL
        const importByUrlBtn = screen.getByLabelText(/Import by url/);
        await userEvent.click(importByUrlBtn);
        const packageUrlInput = screen.getByLabelText(/Package Url/);
        fireEvent.change(packageUrlInput, {
          target: { value: 'https://example.com/pipeline.yaml' },
        });

        // Enter an invalid pipeline name (uppercase letters)
        const pipelineNameInput = await screen.findByLabelText(
          /Pipeline Name \(Kubernetes object name\)/,
        );
        fireEvent.change(pipelineNameInput, { target: { value: 'Invalid-Name' } });

        // Error message should be displayed
        const errorMessage = await screen.findByText(
          /Pipeline name must match Kubernetes naming pattern/,
        );
        expect(errorMessage).toBeInTheDocument();
      });
    });
  });
});
