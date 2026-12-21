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

import { TextFieldProps } from '@mui/material/TextField';
import * as React from 'react';
import DropzoneArea, { DropzoneAreaHandle } from 'src/atoms/DropzoneArea';
import {
  DocumentationCompilePipeline,
  PIPELINE_PACKAGE_ACCEPT,
  PIPELINE_PACKAGE_REJECT_MESSAGE,
  pipelinePackageValidator,
} from 'src/components/UploadPipelineDialog';
import { classes, stylesheet } from 'typestyle';
import BusyButton from 'src/atoms/BusyButton';
import Input from 'src/atoms/Input';
import { CustomRendererProps } from 'src/components/CustomTable';
import { Description } from 'src/components/Description';
import { QUERY_PARAMS, RoutePage, RouteParams } from 'src/components/Router';
import { ToolbarProps } from 'src/components/Toolbar';
import { color, commonCss, padding, zIndex } from 'src/Css';
import { Apis, PipelineSortKeys, BuildInfo } from 'src/lib/Apis';
import { URLParser } from 'src/lib/URLParser';
import { errorToMessage, logger } from 'src/lib/Utils';
import { Page, PageProps } from './Page';
import { NamespaceContext } from 'src/lib/KubeflowClient';
import PrivateSharedSelector from 'src/components/PrivateSharedSelector';
import { BuildInfoContext } from 'src/lib/BuildInfo';
import { V2Pipeline, V2PipelineVersion } from 'src/apisv2/pipeline';
import PipelinesDialogV2 from 'src/components/PipelinesDialogV2';
import { NameWithTooltip } from 'src/components/CustomTableNameColumn';
import { SharedNamespacesInput, validateSharedNamespaces } from 'src/components/PipelineSharing';

import { Button, FormControlLabel, InputAdornment, Radio } from '@mui/material';

interface NewPipelineVersionState {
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
  sharedNamespaces: string[];
}

interface NewPipelineVersionProps extends PageProps {
  buildInfo?: BuildInfo;
  namespace?: string;
}

export enum ImportMethod {
  LOCAL = 'local',
  URL = 'url',
}

const css = stylesheet({
  dropOverlay: {
    backgroundColor: color.lightGrey,
    border: '2px dashed #aaa',
    bottom: 0,
    left: 0,
    padding: '2.5em 0',
    position: 'absolute',
    right: 0,
    textAlign: 'center',
    top: 0,
    zIndex: zIndex.DROP_ZONE_OVERLAY,
  },
  errorMessage: {
    color: 'red',
  },
  nonEditableInput: {
    color: color.secondaryText,
  },
  selectorDialog: {
    // If screen is small, use calc(100% - 120px). If screen is big, use 1200px.
    maxWidth: 1200, // override default maxWidth to expand this dialog further
    minWidth: 680,
    width: 'calc(100% - 120px)',
  },
});

const getK8sNameRegex = () => /^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$/;

const descriptionCustomRenderer: React.FC<CustomRendererProps<string>> = (props) => {
  return <Description description={props.value || ''} forceInline={true} />;
};

export class NewPipelineVersion extends Page<NewPipelineVersionProps, NewPipelineVersionState> {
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

  constructor(props: NewPipelineVersionProps) {
    super(props);

    const urlParser = new URLParser(props);
    const pipelineId = urlParser.get(QUERY_PARAMS.pipelineId);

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
      // Matches PrivateSharedSelector's default. Build info can load after construction, so this
      // must not depend on it; the namespace is only applied in multi-user mode.
      isPrivate: true,
      sharedNamespaces: [],
    };
  }

  public getInitialToolbarState(): ToolbarProps {
    return {
      actions: {},
      breadcrumbs: [{ displayName: 'Pipeline Versions', href: RoutePage.NEW_PIPELINE_VERSION }],
      pageTitle: 'New Pipeline',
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

    const buildInfo = this.props.buildInfo;

    return (
      <div className={classes(commonCss.page, padding(20, 'lr'))}>
        <div className={classes(commonCss.scrollContainer, padding(20, 'lr'))}>
          {/* Two subpages: one for creating version under existing pipeline and one for creating version under new pipeline */}
          <div className={classes(padding(10, 't'))}>Upload pipeline or pipeline version.</div>
          <div className={classes(commonCss.flex, padding(10, 'b'))}>
            <FormControlLabel
              id='createNewPipelineBtn'
              label='Create a new pipeline'
              checked={newPipeline === true}
              control={<Radio color='primary' />}
              onChange={() =>
                this.setState({
                  codeSourceUrl: '',
                  newPipeline: true,
                  pipelineDescription: '',
                  pipelineName: '',
                  pipelineDisplayName: '',
                  pipelineVersionName: '',
                  pipelineVersionDisplayName: '',
                })
              }
            />
            <FormControlLabel
              id='createPipelineVersionUnderExistingPipelineBtn'
              label='Create a new pipeline version under an existing pipeline'
              checked={newPipeline === false}
              control={<Radio color='primary' />}
              onChange={() =>
                this.setState({
                  codeSourceUrl: '',
                  newPipeline: false,
                  pipelineDescription: '',
                  pipelineVersionDescription: '',
                  pipelineName: '',
                  pipelineDisplayName: '',
                  pipelineVersionName: '',
                  pipelineVersionDisplayName: '',
                })
              }
            />
          </div>

          {newPipeline === true && this.props.buildInfo?.apiServerMultiUser && (
            <PrivateSharedSelector
              onChange={(val) => {
                this.setState({ isPrivate: val }, this._validate.bind(this));
              }}
            ></PrivateSharedSelector>
          )}

          {/* Pipeline name and help text for uploading new pipeline */}
          {newPipeline === true && (
            <>
              <div>Upload pipeline with the specified package.</div>
              <Input
                id='newPipelineName'
                value={pipelineName}
                required={true}
                label={
                  'Pipeline Name' +
                  (buildInfo?.pipelineStore === 'kubernetes' ? ' (Kubernetes object name)' : '')
                }
                variant='outlined'
                inputRef={this._pipelineNameRef}
                onChange={this.handleChange('pipelineName')}
                autoFocus={true}
              />
              {buildInfo?.pipelineStore === 'kubernetes' && (
                <Input
                  id='newPipelineDisplayName'
                  value={pipelineDisplayName}
                  required={false}
                  label='Pipeline Display Name'
                  variant='outlined'
                  inputRef={this._pipelineDisplayNameRef}
                  onChange={this.handleChange('pipelineDisplayName')}
                />
              )}
              <Input
                id='pipelineDescription'
                value={pipelineDescription}
                required={false}
                label='Pipeline Description'
                variant='outlined'
                inputRef={this._pipelineDescriptionRef}
                onChange={this.handleChange('pipelineDescription')}
              />
              {this._canShareOnUpload() && (
                <SharedNamespacesInput
                  id='newPipelineSharedNamespaces'
                  namespaces={this.state.sharedNamespaces}
                  onChange={(sharedNamespaces) =>
                    this.setState({ sharedNamespaces }, this._validate.bind(this))
                  }
                  ownerNamespace={this.props.namespace}
                />
              )}
              {/* Choose a local file for package or specify a url for package */}
            </>
          )}

          {/* Pipeline selector and help text for uploading new pipeline version */}
          {newPipeline === false && (
            <>
              <div>Upload pipeline version with the specified package.</div>
              {/* Select pipeline */}
              <Input
                value={pipelineDisplayName || pipelineName}
                required={true}
                label='Pipeline'
                disabled={true}
                variant='outlined'
                inputRef={this._pipelineNameRef}
                onChange={this.handleChange('pipelineName')}
                slotProps={{
                  input: {
                    classes: { disabled: css.nonEditableInput },
                    endAdornment: (
                      <InputAdornment position='end'>
                        <Button
                          color='secondary'
                          id='choosePipelineBtn'
                          onClick={() => this.setStateSafe({ pipelineSelectorOpen: true })}
                          style={{ padding: '3px 5px', margin: 0 }}
                        >
                          Choose
                        </Button>
                      </InputAdornment>
                    ),
                    readOnly: true,
                  },
                }}
              />

              <PipelinesDialogV2
                {...this.props}
                open={pipelineSelectorOpen}
                selectorDialog={css.selectorDialog}
                onClose={(confirmed, selectedPipeline?: V2Pipeline) => {
                  this.setStateSafe({ unconfirmedSelectedPipeline: selectedPipeline }, () => {
                    this._pipelineSelectorClosed(confirmed);
                  });
                }}
                namespace={this.props.namespace}
                pipelineSelectorColumns={this.pipelineSelectorColumns}
              ></PipelinesDialogV2>

              {/* Set pipeline version name */}
              <Input
                id='pipelineVersionName'
                label={
                  'Pipeline Version Name' +
                  (buildInfo?.pipelineStore === 'kubernetes' ? ' (Kubernetes object name)' : '')
                }
                inputRef={this._pipelineVersionNameRef}
                required={true}
                onChange={this.handleChange('pipelineVersionName')}
                value={pipelineVersionName}
                autoFocus={true}
                variant='outlined'
              />
              {buildInfo?.pipelineStore === 'kubernetes' && (
                <Input
                  id='pipelineVersionDisplayName'
                  label='Pipeline Version Display Name'
                  inputRef={this._pipelineVersionDisplayNameRef}
                  required={false}
                  onChange={this.handleChange('pipelineVersionDisplayName')}
                  value={pipelineVersionDisplayName}
                  variant='outlined'
                />
              )}
              <Input
                id='pipelineVersionDescription'
                value={pipelineVersionDescription}
                required={false}
                label='Pipeline Version Description'
                variant='outlined'
                onChange={this.handleChange('pipelineVersionDescription')}
              />
            </>
          )}

          {/* Different package explanation based on import method*/}
          {this.state.importMethod === ImportMethod.LOCAL && (
            <>
              <div className={padding(10, 'b')}>
                Choose a pipeline package file from your computer, and give the pipeline a unique
                name.
                <br />
                You can also drag and drop the file here.
              </div>
              <DocumentationCompilePipeline />
            </>
          )}
          {this.state.importMethod === ImportMethod.URL && (
            <>
              <div className={padding(10, 'b')}>URL must be publicly accessible.</div>
              <DocumentationCompilePipeline />
            </>
          )}

          {/* Different package input field based on import method*/}
          <div className={classes(commonCss.flex, padding(10, 'b'))}>
            <FormControlLabel
              id='localPackageBtn'
              label='Upload a file'
              checked={importMethod === ImportMethod.LOCAL}
              control={<Radio color='primary' />}
              onChange={() => this.setState({ importMethod: ImportMethod.LOCAL })}
            />
            <DropzoneArea
              id='dropZone'
              onDrop={this._onDrop.bind(this)}
              onDropRejected={this._onDropRejected.bind(this)}
              onDragEnter={this._onDropzoneDragEnter.bind(this)}
              onDragLeave={this._onDropzoneDragLeave.bind(this)}
              accept={PIPELINE_PACKAGE_ACCEPT}
              validator={pipelinePackageValidator}
              disabled={importMethod === ImportMethod.URL}
              style={{ position: 'relative' }}
              ref={this._dropzoneRef}
              inputProps={{ tabIndex: -1 }}
            >
              {dropzoneActive && <div className={css.dropOverlay}>Drop files..</div>}
              <Input
                data-testid='uploadFileInput'
                onChange={this.handleChange('fileName')}
                value={fileName}
                required={true}
                label='File'
                variant='outlined'
                disabled={importMethod === ImportMethod.URL}
                // Find a better to align this input box with others
                slotProps={{
                  input: {
                    endAdornment: (
                      <InputAdornment position='end'>
                        <Button
                          color='secondary'
                          onClick={() => this._dropzoneRef.current!.open()}
                          style={{ padding: '3px 5px', margin: 0, whiteSpace: 'nowrap' }}
                          disabled={importMethod === ImportMethod.URL}
                        >
                          Choose file
                        </Button>
                      </InputAdornment>
                    ),
                    readOnly: true,
                    style: {
                      maxWidth: 2000,
                      width: 455,
                    },
                  },
                }}
              />
            </DropzoneArea>
          </div>
          <div className={classes(commonCss.flex, padding(10, 'b'))}>
            <FormControlLabel
              id='remotePackageBtn'
              label='Import by url'
              checked={importMethod === ImportMethod.URL}
              control={<Radio color='primary' />}
              onChange={() => this.setState({ importMethod: ImportMethod.URL })}
            />
            <Input
              id='pipelinePackageUrl'
              label='Package Url'
              multiline={true}
              onChange={this.handleChange('packageUrl')}
              value={packageUrl}
              variant='outlined'
              disabled={importMethod === ImportMethod.LOCAL}
              // Find a better to align this input box with others
              style={{
                maxWidth: 2000,
                width: 465,
              }}
            />
          </div>

          {/* Fill pipeline version code source url */}
          <Input
            id='pipelineVersionCodeSource'
            label='Code Source'
            multiline={true}
            onChange={this.handleChange('codeSourceUrl')}
            required={false}
            value={codeSourceUrl}
            variant='outlined'
          />

          {/* Create pipeline or pipeline version */}
          <div className={commonCss.flex}>
            <BusyButton
              id='createNewPipelineOrVersionBtn'
              disabled={!!validationError}
              busy={isbeingCreated}
              className={commonCss.buttonAction}
              title={'Create'}
              onClick={this._create.bind(this)}
            />
            <Button
              id='cancelNewPipelineOrVersionBtn'
              onClick={() => this.props.navigate(RoutePage.PIPELINES)}
            >
              Cancel
            </Button>
            <div className={css.errorMessage}>{validationError}</div>
          </div>
        </div>
      </div>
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

  public handleChange = (name: string) => (event: any) => {
    const value = (event.target as TextFieldProps).value;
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
    this.setState({ isbeingCreated: true }, async () => {
      try {
        let namespace: undefined | string;
        if (this.props.buildInfo?.apiServerMultiUser) {
          if (this.state.isPrivate) {
            namespace = this.props.namespace;
          }
        }
        const sharedNamespaces = this._canShareOnUpload() ? this.state.sharedNamespaces : [];
        // 3 use case for now:
        // (1) new pipeline (and a default version) from local file
        // (2) new pipeline (and a default version) from url
        // (3) new pipeline version (under an existing pipeline) from url
        let pipelineVersionResponse: V2PipelineVersion;
        if (this.state.newPipeline && this.state.importMethod === ImportMethod.LOCAL) {
          const pipelineResponse = await Apis.uploadPipelineV2(
            this.state.pipelineName!,
            this.state.pipelineDisplayName!,
            this.state.pipelineDescription,
            this.state.file!,
            namespace,
            this.state.codeSourceUrl || undefined,
            sharedNamespaces,
          );
          const listVersionsResponse = await Apis.pipelineServiceApiV2.listPipelineVersions(
            pipelineResponse.pipeline_id!,
            undefined,
            1, // Only need the latest one
            'created_at desc',
          );
          if (listVersionsResponse.pipeline_versions) {
            pipelineVersionResponse = listVersionsResponse.pipeline_versions[0];
          } else {
            throw new Error('Pipeline is empty');
          }
        } else if (this.state.newPipeline && this.state.importMethod === ImportMethod.URL) {
          const newPipeline: V2Pipeline = {
            description: this.state.pipelineDescription,
            display_name: this.state.pipelineName,
            name: this.state.pipelineName,
            namespace,
            sharing: sharedNamespaces.length ? { namespaces: sharedNamespaces } : undefined,
          };
          const createPipelineResponse =
            await Apis.pipelineServiceApiV2.createPipeline(newPipeline);
          this.setState({ pipelineId: createPipelineResponse.pipeline_id });
          pipelineVersionResponse = await this._createPipelineVersion();
        } else {
          pipelineVersionResponse = await this._createPipelineVersion();
        }

        // If success, go to pipeline details page of the new version
        this.props.navigate(
          RoutePage.PIPELINE_DETAILS.replace(
            `:${RouteParams.pipelineId}`,
            pipelineVersionResponse.pipeline_id! /* pipeline id of this version */,
          ).replace(
            `:${RouteParams.pipelineVersionId}`,
            pipelineVersionResponse.pipeline_version_id!,
          ),
        );
        this.props.updateSnackbar({
          autoHideDuration: 10000,
          message: `Successfully created new pipeline version: ${pipelineVersionResponse.display_name}`,
          open: true,
        });
      } catch (err) {
        const errorMessage = await errorToMessage(err);
        await this.showErrorDialog('Pipeline version creation failed', errorMessage);
        logger.error('Error creating pipeline version:', err);
        this.setState({ isbeingCreated: false });
      }
    });
  }

  private async _createPipelineVersion(): Promise<V2PipelineVersion> {
    if (this.state.importMethod === ImportMethod.LOCAL) {
      if (!this.state.file) {
        throw new Error('File should be selected');
      }
      return Apis.uploadPipelineVersionV2(
        this.state.pipelineVersionName,
        this.state.pipelineVersionDisplayName,
        this.state.pipelineId!,
        this.state.file,
        this.state.pipelineVersionDescription,
        this.state.codeSourceUrl || undefined,
      );
    } else {
      // this.state.importMethod === ImportMethod.URL
      let newPipeline: V2PipelineVersion = {
        pipeline_id: this.state.pipelineId,
        display_name: this.state.pipelineVersionDisplayName,
        name: this.state.pipelineVersionName,
        description: this.state.pipelineVersionDescription,
        package_url: { pipeline_url: this.state.packageUrl },
        code_source_url: this.state.codeSourceUrl || undefined,
      };
      return Apis.pipelineServiceApiV2.createPipelineVersion(this.state.pipelineId!, newPipeline);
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
        if (!packageUrl && !fileName) {
          throw new Error('Must specify either package url  or file in .yaml, .zip, or .tar.gz');
        }
        if (!pipelineName) {
          throw new Error('Pipeline name is required');
        }
        if (this._canShareOnUpload()) {
          const sharingError = validateSharedNamespaces(
            this.state.sharedNamespaces,
            this.props.namespace,
          );
          if (sharingError) {
            throw new Error(sharingError);
          }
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
        if (!packageUrl && !fileName) {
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

  // Only new private pipelines in multi-user mode can name consumer namespaces.
  private _canShareOnUpload(): boolean {
    return (
      !!this.props.buildInfo?.apiServerMultiUser &&
      !!this.props.namespace &&
      this.state.newPipeline &&
      this.state.isPrivate
    );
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

const EnhancedNewPipelineVersion: React.FC<PageProps> = (props) => {
  const buildInfo = React.useContext(BuildInfoContext);
  const namespace = React.useContext(NamespaceContext);

  return <NewPipelineVersion {...props} buildInfo={buildInfo} namespace={namespace} />;
};

export default EnhancedNewPipelineVersion;
