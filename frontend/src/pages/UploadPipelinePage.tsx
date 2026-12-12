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

import { PageContainer } from 'src/components/layout/PageContainer';
import * as React from 'react';
import { Button } from 'src/components/ui/button';
import { TextField } from 'src/components/ui/text-field';
import 'src/components/pipelines/PipelineForms.css';
import DropzoneArea, { DropzoneAreaHandle } from 'src/atoms/DropzoneArea';
import {
  DocumentationCompilePipeline,
  PIPELINE_PACKAGE_ACCEPT,
  PIPELINE_PACKAGE_REJECT_MESSAGE,
  pipelinePackageValidator,
} from 'src/components/UploadPipelineDialog';
import { CustomRendererProps } from 'src/components/CustomTable';
import { NameWithTooltip } from 'src/components/CustomTableNameColumn';
import { Description } from 'src/components/Description';
import { QUERY_PARAMS, RoutePage, RouteParams } from 'src/components/Router';
import { ToolbarProps } from 'src/lib/PageChromeTypes';
import { Apis, PipelineSortKeys, BuildInfo } from 'src/lib/Apis';
import { URLParser } from 'src/lib/URLParser';
import { errorToMessage, logger } from 'src/lib/Utils';
import { Page, PageProps } from './Page';
import { NamespaceContext } from 'src/lib/KubeflowClient';
import PrivateSharedSelector from 'src/components/PrivateSharedSelector';
import { BuildInfoContext } from 'src/lib/BuildInfo';
import { V2Pipeline, V2PipelineVersion } from 'src/apisv2/pipeline';
import PipelineSelectorDialog from 'src/components/PipelineSelectorDialog';
import { discoverUploadedPipelineVersion } from 'src/lib/PipelineVersionDiscovery';

interface UploadIntent {
  file: File | null;
  key: string;
}

interface UploadPipelineControllerState {
  validationError: string;
  isbeingCreated: boolean;
  errorMessage: string;

  pipelineDescription: string;
  pipelineId?: string;
  pipelineName?: string;
  pipelineDisplayName?: string;
  pipelineVersionName: string;
  pipelineVersionDisplayName: string;
  pipelineVersionDescription: string;
  pipeline?: V2Pipeline;

  codeSourceUrl: string;

  // Package can be local file or url
  importMethod: ImportMethod;
  fileName: string;
  file: File | null;
  packageUrl: string;
  dropzoneActive: boolean;

  // Create a new pipeline or not
  newPipeline: boolean;

  // Select existing pipeline
  pipelineSelectorOpen: boolean;
  unconfirmedSelectedPipeline?: V2Pipeline;

  isPrivate: boolean;
}

interface UploadPipelineControllerProps extends PageProps {
  buildInfo?: BuildInfo;
  namespace?: string;
}

export enum ImportMethod {
  LOCAL = 'local',
  URL = 'url',
}

const getK8sNameRegex = () => /^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$/;

const descriptionCustomRenderer: React.FC<CustomRendererProps<string>> = (props) => {
  return <Description description={props.value || ''} forceInline={true} />;
};

export class UploadPipelineController extends Page<
  UploadPipelineControllerProps,
  UploadPipelineControllerState
> {
  private _creationPending = false;
  private _urlPipeline?: { pipelineId: string; intent: UploadIntent };
  private _uploadedPipeline?: { pipelineId: string; intent: UploadIntent };
  private _activeUploadIntent?: UploadIntent;
  private _discoveryAbort?: AbortController;

  private _uploadIntent(): UploadIntent {
    const {
      file,
      newPipeline,
      importMethod,
      pipelineName,
      pipelineDisplayName,
      pipelineDescription,
      codeSourceUrl,
      isPrivate,
    } = this.state;
    return {
      file,
      key: JSON.stringify([
        newPipeline,
        importMethod,
        pipelineName,
        pipelineDisplayName,
        pipelineDescription,
        codeSourceUrl,
        isPrivate,
        this.props.namespace,
        this.props.buildInfo?.apiServerMultiUser,
        importMethod === ImportMethod.URL ? this.state.packageUrl : undefined,
      ]),
    };
  }

  private _sameUploadIntent(intent: UploadIntent): boolean {
    const current = this._uploadIntent();
    return current.file === intent.file && current.key === intent.key;
  }

  public componentDidUpdate(): void {
    // Synchronize external discovery work with the currently edited upload intent.
    if (this._activeUploadIntent && !this._sameUploadIntent(this._activeUploadIntent)) {
      this._discoveryAbort?.abort();
    }
    if (this._urlPipeline && !this._sameUploadIntent(this._urlPipeline.intent))
      this._urlPipeline = undefined;
    if (this._uploadedPipeline && !this._sameUploadIntent(this._uploadedPipeline.intent)) {
      this._uploadedPipeline = undefined;
    }
  }

  public componentWillUnmount(): void {
    this._discoveryAbort?.abort();
    super.componentWillUnmount();
  }
  private _dropzoneRef = React.createRef<DropzoneAreaHandle>();
  private _pipelineVersionNameRef = React.createRef<HTMLInputElement>();
  private _pipelineVersionDisplayNameRef = React.createRef<HTMLInputElement>();
  private _pipelineNameRef = React.createRef<HTMLInputElement>();
  private _pipelineDisplayNameRef = React.createRef<HTMLInputElement>();
  private _pipelineDescriptionRef = React.createRef<HTMLInputElement>();

  private pipelineSelectorColumns = [
    {
      label: 'Pipeline name',
      flex: 1,
      sortKey: PipelineSortKeys.DISPLAY_NAME,
      customRenderer: NameWithTooltip,
    },
    { label: 'Description', flex: 2, customRenderer: descriptionCustomRenderer },
    { label: 'Uploaded on', flex: 1, sortKey: PipelineSortKeys.CREATED_AT },
  ];

  constructor(props: UploadPipelineControllerProps) {
    super(props);

    const urlParser = new URLParser(props);
    const pipelineId = urlParser.get(QUERY_PARAMS.pipelineId);

    let isPrivate = false;
    if (props.buildInfo?.apiServerMultiUser) {
      isPrivate = true;
    }

    this.state = {
      codeSourceUrl: '',
      dropzoneActive: false,
      errorMessage: '',
      file: null,
      fileName: '',
      importMethod: ImportMethod.URL,
      isbeingCreated: false,
      newPipeline: pipelineId ? false : true,
      packageUrl: '',
      pipelineDescription: '',
      pipelineId: '',
      pipelineName: '',
      pipelineDisplayName: '',
      pipelineSelectorOpen: false,
      pipelineVersionName: '',
      pipelineVersionDisplayName: '',
      pipelineVersionDescription: '',
      validationError: '',
      isPrivate,
    };
  }

  public getInitialToolbarState(): ToolbarProps {
    return {
      actions: {},
      breadcrumbs: [{ displayName: 'Pipeline Versions', href: RoutePage.NEW_PIPELINE_VERSION }],
      pageTitle: 'New pipeline',
    };
  }

  public render(): React.JSX.Element {
    const {
      packageUrl,
      pipelineName,
      pipelineDisplayName,
      pipelineVersionName,
      pipelineVersionDisplayName,
      pipelineVersionDescription,
      isbeingCreated,
      validationError,
      pipelineSelectorOpen,
      codeSourceUrl,
      importMethod,
      newPipeline,
      pipelineDescription,
      fileName,
      dropzoneActive,
    } = this.state;
    const kubernetesStore = this.props.buildInfo?.pipelineStore === 'kubernetes';
    return (
      <PageContainer className='kfp-pipeline-form-page'>
        <form
          className='kfp-pipeline-form'
          onSubmit={(event) => {
            event.preventDefault();
            if (!validationError && !isbeingCreated) void this._create();
          }}
        >
          <section className='kfp-pipeline-form-card'>
            <h2>Pipeline</h2>
            <fieldset className='kfp-pipeline-choice'>
              <legend>Upload pipeline or pipeline version.</legend>
              <label>
                <input
                  id='createNewPipelineBtn'
                  name='pipeline-kind'
                  type='radio'
                  checked={newPipeline}
                  onChange={() =>
                    this.setState(
                      {
                        codeSourceUrl: '',
                        newPipeline: true,
                        pipelineDescription: '',
                        pipelineName: '',
                        pipelineDisplayName: '',
                        pipelineVersionName: '',
                        pipelineVersionDisplayName: '',
                      },
                      this._validate.bind(this),
                    )
                  }
                />
                Create a new pipeline
              </label>
              <label>
                <input
                  id='createPipelineVersionUnderExistingPipelineBtn'
                  name='pipeline-kind'
                  type='radio'
                  checked={!newPipeline}
                  onChange={() =>
                    this.setState(
                      {
                        codeSourceUrl: '',
                        newPipeline: false,
                        pipelineDescription: '',
                        pipelineVersionDescription: '',
                        pipelineName: '',
                        pipelineDisplayName: '',
                        pipelineVersionName: '',
                        pipelineVersionDisplayName: '',
                      },
                      this._validate.bind(this),
                    )
                  }
                />
                Create a new pipeline version under an existing pipeline
              </label>
            </fieldset>
            {newPipeline && this.props.buildInfo?.apiServerMultiUser && (
              <PrivateSharedSelector
                value={this.state.isPrivate}
                onChange={(isPrivate) => this.setState({ isPrivate })}
              />
            )}
            {newPipeline ? (
              <>
                <TextField
                  id='newPipelineName'
                  value={pipelineName}
                  required
                  label={'Pipeline Name' + (kubernetesStore ? ' (Kubernetes object name)' : '')}
                  ref={this._pipelineNameRef}
                  onChange={this.handleChange('pipelineName')}
                  autoFocus
                />
                {kubernetesStore && (
                  <TextField
                    id='newPipelineDisplayName'
                    value={pipelineDisplayName}
                    label='Pipeline Display Name'
                    ref={this._pipelineDisplayNameRef}
                    onChange={this.handleChange('pipelineDisplayName')}
                  />
                )}
                <TextField
                  id='pipelineDescription'
                  value={pipelineDescription}
                  label='Pipeline Description'
                  ref={this._pipelineDescriptionRef}
                  onChange={this.handleChange('pipelineDescription')}
                />
              </>
            ) : (
              <>
                <TextField
                  value={pipelineDisplayName || pipelineName}
                  required
                  label='Pipeline'
                  readOnly
                  ref={this._pipelineNameRef}
                  trailingContent={
                    <Button
                      variant='secondary'
                      id='choosePipelineBtn'
                      onClick={() => this.setStateSafe({ pipelineSelectorOpen: true })}
                    >
                      Choose
                    </Button>
                  }
                />
                <PipelineSelectorDialog
                  {...this.props}
                  open={pipelineSelectorOpen}
                  namespace={this.props.namespace}
                  pipelineSelectorColumns={this.pipelineSelectorColumns}
                  onClose={(confirmed, selectedPipeline?: V2Pipeline) =>
                    this.setStateSafe({ unconfirmedSelectedPipeline: selectedPipeline }, () =>
                      this._pipelineSelectorClosed(confirmed),
                    )
                  }
                />
                <TextField
                  id='pipelineVersionName'
                  label={
                    'Pipeline Version Name' + (kubernetesStore ? ' (Kubernetes object name)' : '')
                  }
                  ref={this._pipelineVersionNameRef}
                  required
                  onChange={this.handleChange('pipelineVersionName')}
                  value={pipelineVersionName}
                  autoFocus
                />
                {kubernetesStore && (
                  <TextField
                    id='pipelineVersionDisplayName'
                    label='Pipeline Version Display Name'
                    ref={this._pipelineVersionDisplayNameRef}
                    onChange={this.handleChange('pipelineVersionDisplayName')}
                    value={pipelineVersionDisplayName}
                  />
                )}
                <TextField
                  id='pipelineVersionDescription'
                  value={pipelineVersionDescription}
                  label='Pipeline Version Description'
                  onChange={this.handleChange('pipelineVersionDescription')}
                />
              </>
            )}
          </section>
          <section className='kfp-pipeline-form-card'>
            <h2>Package</h2>
            <fieldset className='kfp-pipeline-choice'>
              <legend>Pipeline package source</legend>
              <label>
                <input
                  id='localPackageBtn'
                  name='package-source'
                  type='radio'
                  checked={importMethod === ImportMethod.LOCAL}
                  onChange={() =>
                    this.setState({ importMethod: ImportMethod.LOCAL }, this._validate.bind(this))
                  }
                />
                Upload a file
              </label>
              <label>
                <input
                  id='remotePackageBtn'
                  name='package-source'
                  type='radio'
                  checked={importMethod === ImportMethod.URL}
                  onChange={() =>
                    this.setState({ importMethod: ImportMethod.URL }, this._validate.bind(this))
                  }
                />
                Import by url
              </label>
            </fieldset>
            <DocumentationCompilePipeline />
            <div className='kfp-pipeline-dropzone'>
              <DropzoneArea
                id='dropZone'
                aria-label='Pipeline package drop zone'
                onDrop={this._onDrop.bind(this)}
                onDropRejected={this._onDropRejected.bind(this)}
                onDragEnter={this._onDropzoneDragEnter.bind(this)}
                onDragLeave={this._onDropzoneDragLeave.bind(this)}
                accept={PIPELINE_PACKAGE_ACCEPT}
                validator={pipelinePackageValidator}
                disabled={importMethod === ImportMethod.URL}
                ref={this._dropzoneRef}
                inputProps={{ tabIndex: -1 }}
              >
                {dropzoneActive && <div className='kfp-pipeline-drop-overlay'>Drop files…</div>}
                <TextField
                  data-testid='uploadFileInput'
                  value={fileName}
                  required={importMethod === ImportMethod.LOCAL}
                  label='File'
                  readOnly
                  disabled={importMethod === ImportMethod.URL}
                  trailingContent={
                    <Button
                      variant='secondary'
                      onClick={() => this._dropzoneRef.current?.open()}
                      disabled={importMethod === ImportMethod.URL}
                    >
                      Choose file
                    </Button>
                  }
                />
                <p className='kfp-pipeline-form-hint'>You can also drag and drop the file here.</p>
              </DropzoneArea>
            </div>
            <TextField
              id='pipelinePackageUrl'
              label='Package Url'
              multiline
              onChange={this.handleChange('packageUrl')}
              value={packageUrl}
              disabled={importMethod === ImportMethod.LOCAL}
              required={importMethod === ImportMethod.URL}
              hint='URL must be publicly accessible.'
            />
          </section>
          <section className='kfp-pipeline-form-card'>
            <h2>Source</h2>
            <TextField
              id='pipelineVersionCodeSource'
              label='Code Source'
              multiline
              onChange={this.handleChange('codeSourceUrl')}
              value={codeSourceUrl}
            />
          </section>
          <div className='kfp-pipeline-form-actions'>
            <Button
              id='createNewPipelineOrVersionBtn'
              type='submit'
              disabled={!!validationError || isbeingCreated}
              aria-busy={isbeingCreated}
            >
              {this._uploadedPipeline && this._sameUploadIntent(this._uploadedPipeline.intent)
                ? 'Retry version discovery'
                : 'Create'}
            </Button>
            <Button
              variant='secondary'
              id='cancelNewPipelineOrVersionBtn'
              disabled={isbeingCreated}
              onClick={() => this.props.navigate(RoutePage.PIPELINES)}
            >
              Cancel
            </Button>
            {validationError && (
              <p role='status' className='kfp-pipeline-form-error'>
                {validationError}
              </p>
            )}
          </div>
        </form>
      </PageContainer>
    );
  }

  public async refresh(): Promise<void> {
    return;
  }

  public async componentDidMount(): Promise<void> {
    this._isMounted = true;
    const urlParser = new URLParser(this.props);
    const pipelineId = urlParser.get(QUERY_PARAMS.pipelineId);
    if (pipelineId) {
      const pipelineResponse = await Apis.pipelineServiceApiV2.getPipeline(pipelineId);
      const currDate = new Date();
      this.setStateSafe(
        {
          pipelineId,
          pipelineName: pipelineResponse.display_name,
          pipeline: pipelineResponse,
          pipelineVersionName:
            pipelineResponse.display_name +
            '-version-at-' +
            currDate.toISOString().toLowerCase().replace(/:/g, '-'),
        },
        () => {
          this._validate();
        },
      );
    } else {
      this._validate();
    }
  }

  public handleChange =
    (name: string) => (event: React.ChangeEvent<HTMLInputElement | HTMLTextAreaElement>) => {
      const value = event.target.value;
      this.setState({ [name]: value } as any, this._validate.bind(this));

      // When pipeline name is changed, we have some special logic
      if (name === 'pipelineName') {
        // Suggest a version name based on pipeline name
        const currDate = new Date();
        this.setState(
          {
            pipelineVersionName:
              value + '-version-at-' + currDate.toISOString().toLowerCase().replace(/:/g, '-'),
          },
          this._validate.bind(this),
        );
      }
    };

  protected async _pipelineSelectorClosed(confirmed: boolean): Promise<void> {
    let { pipeline } = this.state;
    const currDate = new Date();
    if (confirmed && this.state.unconfirmedSelectedPipeline) {
      pipeline = this.state.unconfirmedSelectedPipeline;
    }

    this.setStateSafe(
      {
        pipeline,
        pipelineId: (pipeline && pipeline.pipeline_id) || '',
        pipelineName: (pipeline && pipeline.name) || '',
        pipelineDisplayName: (pipeline && pipeline.display_name) || '',
        pipelineSelectorOpen: false,
        // Suggest a version name based on pipeline name
        pipelineVersionName:
          (pipeline &&
            pipeline.name +
              '-version-at-' +
              currDate.toISOString().toLowerCase().replace(/:/g, '-')) ||
          '',
      },
      () => this._validate(),
    );
  }

  protected _onDropForTest(files: File[]): void {
    if (files.length) {
      this._onDrop(files);
    }
  }

  private async _create(): Promise<void> {
    if (this._creationPending || this.state.validationError) return;
    this._creationPending = true;
    this.setState({ isbeingCreated: true }, async () => {
      try {
        let namespace: undefined | string;
        if (this.props.buildInfo?.apiServerMultiUser) {
          if (this.state.isPrivate) {
            namespace = this.props.namespace;
          }
        }
        // 3 use case for now:
        // (1) new pipeline (and a default version) from local file
        // (2) new pipeline (and a default version) from url
        // (3) new pipeline version (under an existing pipeline) from url
        let pipelineVersionResponse: V2PipelineVersion;
        if (this.state.newPipeline && this.state.importMethod === ImportMethod.LOCAL) {
          const intent = this._uploadIntent();
          this._activeUploadIntent = intent;
          const controller = new AbortController();
          this._discoveryAbort = controller;
          let pipelineId = this._uploadedPipeline?.pipelineId;
          if (!pipelineId) {
            const pipelineResponse = await Apis.uploadPipelineV2(
              this.state.pipelineName!,
              this.state.pipelineDisplayName!,
              this.state.pipelineDescription,
              this.state.file!,
              namespace,
              this.state.codeSourceUrl || undefined,
            );
            if (controller.signal.aborted || !this._isMounted) return;
            pipelineId = pipelineResponse.pipeline_id;
            if (!pipelineId) throw new Error('Upload response did not include a pipeline ID.');
            this._uploadedPipeline = { pipelineId, intent };
          }
          pipelineVersionResponse = await discoverUploadedPipelineVersion(
            pipelineId,
            (signal) =>
              Apis.pipelineServiceApiV2.listPipelineVersions(
                pipelineId!,
                undefined,
                1,
                'created_at desc',
                undefined,
                { signal },
              ),
            controller.signal,
          );
          if (controller.signal.aborted || !this._isMounted || !this._sameUploadIntent(intent))
            return;
        } else if (this.state.newPipeline && this.state.importMethod === ImportMethod.URL) {
          const submitted = this.state;
          const intent = this._uploadIntent();
          let pipelineId = this._urlPipeline?.pipelineId;
          if (!pipelineId) {
            const pipeline: V2Pipeline = {
              description: submitted.pipelineDescription,
              display_name: submitted.pipelineDisplayName || submitted.pipelineName,
              name: submitted.pipelineName,
              namespace,
            };
            pipelineId = (await Apis.pipelineServiceApiV2.createPipeline(pipeline)).pipeline_id;
            if (!this._isMounted) return;
            if (!pipelineId) throw new Error('Creation response did not include a pipeline ID.');
            if (this._sameUploadIntent(intent)) this._urlPipeline = { pipelineId, intent };
          }
          pipelineVersionResponse = await this._createPipelineVersion(pipelineId, submitted);
        } else {
          pipelineVersionResponse = await this._createPipelineVersion(this.state.pipelineId!);
        }

        // If success, go to pipeline details page of the new version
        this.props.navigate(
          RoutePage.PIPELINE_DETAILS.replace(
            `:${RouteParams.pipelineId}`,
            encodeURIComponent(
              pipelineVersionResponse.pipeline_id!,
            ) /* pipeline id of this version */,
          ).replace(
            `:${RouteParams.pipelineVersionId}`,
            encodeURIComponent(pipelineVersionResponse.pipeline_version_id!),
          ),
        );
        this.props.updateSnackbar({
          autoHideDuration: 10000,
          message: `Successfully created new pipeline version: ${pipelineVersionResponse.display_name}`,
          open: true,
        });
      } catch (err) {
        if (!this._isMounted || this._discoveryAbort?.signal.aborted) return;
        const errorMessage = await errorToMessage(err);
        if (!this._isMounted || this._discoveryAbort?.signal.aborted) return;
        const uploaded = this._uploadedPipeline;
        await this.showErrorDialog(
          uploaded
            ? 'Pipeline uploaded; version discovery failed'
            : 'Pipeline version creation failed',
          uploaded
            ? `Your pipeline was uploaded successfully. ${errorMessage} Retry version discovery; your file will not be uploaded again.`
            : errorMessage,
        );
        logger.error('Error creating pipeline version:', err);
      } finally {
        this._creationPending = false;
        this._activeUploadIntent = undefined;
        this._discoveryAbort = undefined;
        if (this._isMounted) this.setState({ isbeingCreated: false });
      }
    });
  }

  private async _createPipelineVersion(
    pipelineId: string,
    submitted = this.state,
  ): Promise<V2PipelineVersion> {
    if (submitted.importMethod === ImportMethod.LOCAL) {
      if (!submitted.file) {
        throw new Error('File should be selected');
      }
      return Apis.uploadPipelineVersionV2(
        submitted.pipelineVersionName,
        submitted.pipelineVersionDisplayName,
        pipelineId,
        submitted.file,
        submitted.pipelineVersionDescription,
        submitted.codeSourceUrl || undefined,
      );
    } else {
      // submitted.importMethod === ImportMethod.URL
      let newPipeline: V2PipelineVersion = {
        pipeline_id: pipelineId,
        display_name: submitted.pipelineVersionDisplayName,
        name: submitted.pipelineVersionName,
        description: submitted.pipelineVersionDescription,
        package_url: { pipeline_url: submitted.packageUrl },
        code_source_url: submitted.codeSourceUrl || undefined,
      };
      return Apis.pipelineServiceApiV2.createPipelineVersion(pipelineId, newPipeline);
    }
  }

  private _validate(): void {
    // Validate state
    // 3 valid use case for now:
    // (1) new pipeline (and a default version) from local file
    // (2) new pipeline (and a default version) from url
    // (3) new pipeline version (under an existing pipeline) from url
    const { fileName, pipeline, pipelineVersionName, packageUrl, newPipeline, pipelineName } =
      this.state;
    try {
      if (newPipeline) {
        if (this.state.importMethod === ImportMethod.URL ? !packageUrl?.trim() : !fileName) {
          throw new Error('Must specify either package url  or file in .yaml, .zip, or .tar.gz');
        }
        if (!pipelineName) {
          throw new Error('Pipeline name is required');
        }
        if (this.props.buildInfo?.pipelineStore === 'kubernetes') {
          if (!getK8sNameRegex().test(pipelineName)) {
            throw new Error(
              'Pipeline name must match Kubernetes naming pattern: lowercase letters, numbers, hyphens, and dots',
            );
          }
        }
      } else {
        if (!pipeline) {
          throw new Error('Pipeline is required');
        }
        if (!pipelineVersionName) {
          throw new Error('Pipeline version name name is required');
        }
        if (pipelineVersionName && pipelineVersionName.length > 100) {
          throw new Error('Pipeline version name must contain no more than 100 characters');
        }
        if (this.props.buildInfo?.pipelineStore === 'kubernetes') {
          if (!getK8sNameRegex().test(pipelineVersionName)) {
            throw new Error(
              'Pipeline version name must match Kubernetes naming pattern: lowercase letters, numbers, hyphens, and dots',
            );
          }
        }
        if (this.state.importMethod === ImportMethod.URL ? !packageUrl?.trim() : !fileName) {
          throw new Error('Please specify either package url or file in .yaml, .zip, or .tar.gz');
        }
      }
      this.setState({ validationError: '' });
    } catch (err) {
      this.setState({
        validationError:
          err instanceof Error ? err.message : 'Validation failed for pipeline version.',
      });
    }
  }

  private _onDropzoneDragEnter(): void {
    this.setState({ dropzoneActive: true });
  }

  private _onDropzoneDragLeave(): void {
    this.setState({ dropzoneActive: false });
  }

  private _onDrop(files: File[]): void {
    this.setStateSafe(
      {
        dropzoneActive: false,
        file: files[0],
        fileName: files[0].name,
        pipelineName: this.state.pipelineName || files[0].name.split('.')[0],
      },
      () => {
        this._validate();
      },
    );
  }

  private _onDropRejected(): void {
    this.setStateSafe({ dropzoneActive: false, file: null, fileName: '' }, () => {
      this._validate();
    });
    this.props.updateSnackbar({
      autoHideDuration: 5000,
      message: PIPELINE_PACKAGE_REJECT_MESSAGE,
      open: true,
    });
  }
}

const UploadPipelinePage: React.FC<PageProps> = (props) => {
  const buildInfo = React.useContext(BuildInfoContext);
  const namespace = React.useContext(NamespaceContext);

  return <UploadPipelineController {...props} buildInfo={buildInfo} namespace={namespace} />;
};

export default UploadPipelinePage;
