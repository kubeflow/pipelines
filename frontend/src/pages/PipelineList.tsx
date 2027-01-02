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

import { produce as immerProduce } from 'immer';
import * as React from 'react';
import { throwIfPaginationRestartRequired } from 'src/lib/Pagination';
import { Link } from 'react-router';
import { classes } from 'typestyle';
import { V2Pipeline, V2ListPipelinesResponse } from 'src/apisv2/pipeline';
import CustomTable, {
  Column,
  CustomRendererProps,
  ExpandState,
  Row,
} from 'src/components/CustomTable';
import { Description } from 'src/components/Description';
import { getSharedFromNamespace, NameWithSharedFrom } from 'src/components/PipelineSharing';
import { RoutePage, RouteParams } from 'src/components/Router';
import { ToolbarProps } from 'src/components/Toolbar';
import { commonCss, padding } from 'src/Css';
import { errorToMessage, formatDateString } from 'src/lib/Utils';
import { Apis, ListRequest, PipelineSortKeys } from 'src/lib/Apis';
import Buttons, { ButtonKeys } from 'src/lib/Buttons';
import { Page } from './Page';
import PipelineVersionList from './PipelineVersionList';
import { IconButton, Menu, MenuItem, Tooltip } from '@mui/material';
import MoreVertIcon from '@mui/icons-material/MoreVert';

interface DisplayPipeline extends V2Pipeline {
  expandState?: ExpandState;
}

interface PipelineListState {
  moreActionsAnchor: HTMLElement | null;
  displayPipelines: DisplayPipeline[];
  selectedIds: string[];

  // selectedVersionIds is a map from string to string array.
  // For each pipeline, there is a list of selected version ids.
  selectedVersionIds: { [pipelineId: string]: string[] };
}

const descriptionCustomRenderer: React.FC<CustomRendererProps<string>> = (
  props: CustomRendererProps<string>,
) => {
  return <Description description={props.value || ''} forceInline={true} />;
};

const DELETE_SELECT_TITLE = 'Select at least one pipeline and/or one pipeline version to delete';
const DELETE_FOREIGN_TITLE =
  'Pipelines shared from another namespace can only be deleted by their owner namespace';

class PipelineList extends Page<{ namespace?: string }, PipelineListState> {
  private _tableRef = React.createRef<CustomTable>();
  // IDs of shared-in pipelines seen on any page, so selections kept across
  // pagination are still recognized.
  private _foreignPipelineIds = new Set<string>();

  constructor(props: any) {
    super(props);

    this.state = {
      moreActionsAnchor: null,
      displayPipelines: [],
      selectedIds: [],
      selectedVersionIds: {},
    };
  }

  public getInitialToolbarState(): ToolbarProps {
    const buttons = new Buttons(this.props, this.refresh.bind(this));
    return {
      actions: buttons
        .newPipelineVersion('Upload pipeline')
        .refresh(this.refresh.bind(this))
        .deletePipelinesAndPipelineVersions(
          () => this.state.selectedIds,
          () => this.state.selectedVersionIds,
          (pipelineId, ids) => this._selectionChanged(pipelineId, ids),
          false /* useCurrentResource */,
        )
        .getToolbarActionMap(),
      breadcrumbs: [],
      pageTitle: 'Pipelines',
    };
  }

  public render(): React.JSX.Element {
    const columns: Column[] = [
      {
        customRenderer: this._nameCustomRenderer,
        // Leave room for the "Shared from" chip in the namespaced view.
        flex: this.props.namespace ? 2 : 1,
        label: 'Pipeline name',
        sortKey: PipelineSortKeys.DISPLAY_NAME,
      },
      {
        label: 'Description',
        flex: this.props.namespace ? 2 : 3,
        customRenderer: descriptionCustomRenderer,
      },
      { label: 'Uploaded on', sortKey: PipelineSortKeys.CREATED_AT, flex: 1 },
    ];

    const rows: Row[] = this.state.displayPipelines.map((p) => {
      return {
        expandState: p.expandState,
        id: p.pipeline_id!,
        otherFields: [
          {
            display_name: p.display_name,
            name: p.name,
            sharedFrom: getSharedFromNamespace(p, this.props.namespace),
          },
          p.description!,
          formatDateString(p.created_at!),
        ] as any,
      };
    });

    return (
      <div className={classes(commonCss.page, padding(20, 'lr'))}>
        <CustomTable
          ref={this._tableRef}
          columns={columns}
          rows={rows}
          initialSortColumn={PipelineSortKeys.CREATED_AT}
          updateSelection={this._selectionChanged.bind(this, undefined)}
          selectedIds={this.state.selectedIds}
          onPaginationRestart={this._clearPaginationSelection}
          reload={this._reload.bind(this)}
          toggleExpansion={this._toggleRowExpand.bind(this)}
          getExpandComponent={this._getExpandedPipelineComponent.bind(this)}
          filterLabel='Filter pipelines'
          filterActions={
            <>
              <Tooltip title='More actions'>
                <IconButton
                  id='pipeline-more-actions'
                  aria-label='More actions'
                  aria-haspopup='menu'
                  aria-controls={
                    this.state.moreActionsAnchor ? 'pipeline-more-actions-menu' : undefined
                  }
                  aria-expanded={!!this.state.moreActionsAnchor}
                  onClick={(event) => this.setState({ moreActionsAnchor: event.currentTarget })}
                >
                  <MoreVertIcon />
                </IconButton>
              </Tooltip>
              <Menu
                id='pipeline-more-actions-menu'
                anchorEl={this.state.moreActionsAnchor}
                open={!!this.state.moreActionsAnchor}
                onClose={() => this.setState({ moreActionsAnchor: null })}
                slotProps={{ list: { 'aria-labelledby': 'pipeline-more-actions' } }}
              >
                <MenuItem
                  component={Link}
                  to={RoutePage.METADATA_TRANSFER}
                  onClick={() => this.setState({ moreActionsAnchor: null })}
                >
                  Import / export namespace data…
                </MenuItem>
              </Menu>
            </>
          }
          emptyMessage='No pipelines found. Click "Upload pipeline" to start.'
        />
      </div>
    );
  }

  public async refresh(): Promise<void> {
    if (this._tableRef.current) {
      await this._tableRef.current.reload();
    }
  }

  private _toggleRowExpand(rowIndex: number): void {
    const displayPipelines = immerProduce(this.state.displayPipelines, (draft) => {
      draft[rowIndex].expandState =
        draft[rowIndex].expandState === ExpandState.COLLAPSED
          ? ExpandState.EXPANDED
          : ExpandState.COLLAPSED;
    });

    this.setState({ displayPipelines });
  }

  private _getExpandedPipelineComponent(rowIndex: number): React.JSX.Element {
    const pipeline = this.state.displayPipelines[rowIndex];
    return (
      <PipelineVersionList
        pipelineId={pipeline.pipeline_id}
        onError={() => null}
        {...this.props}
        selectedIds={this.state.selectedVersionIds[pipeline.pipeline_id!] || []}
        noFilterBox={true}
        onSelectionChange={this._selectionChanged.bind(this, pipeline.pipeline_id)}
        disableSorting={false}
        disablePaging={false}
      />
    );
  }

  private async _reload(request: ListRequest): Promise<string> {
    let response: V2ListPipelinesResponse;
    let displayPipelines: DisplayPipeline[];
    try {
      response = await Apis.pipelineServiceApiV2.listPipelines(
        this.props.namespace,
        request.pageToken,
        request.pageSize,
        request.sortBy,
        request.filter,
        // Only the multi-user private view has a namespace; it also lists pipelines shared into it.
        this.props.namespace ? true : undefined,
      );
      if (request.isCurrent?.() === false) return '';
      displayPipelines = response.pipelines || [];
      displayPipelines.forEach((exp) => (exp.expandState = ExpandState.COLLAPSED));
      for (const pipeline of displayPipelines) {
        const sharedFrom = getSharedFromNamespace(pipeline, this.props.namespace);
        if (sharedFrom) {
          this._foreignPipelineIds.add(pipeline.pipeline_id!);
        } else {
          this._foreignPipelineIds.delete(pipeline.pipeline_id!);
        }
      }
      this.clearBanner();
    } catch (err) {
      if (request.isCurrent?.() === false) return '';
      await throwIfPaginationRestartRequired(err);
      request.onFailure?.();
      if (request.isCurrent?.() === false) return '';
      const error = err instanceof Error ? err : new Error(await errorToMessage(err));
      if (request.isCurrent?.() === false) return '';
      await this.showPageError('Error: failed to retrieve list of pipelines.', error);
      return '';
    }

    if (request.isCurrent?.() === false) return '';
    this.setStateSafe({ displayPipelines });

    return response.next_page_token || '';
  }

  private _nameCustomRenderer: React.FC<
    CustomRendererProps<{ display_name?: string; name: string; sharedFrom?: string }>
  > = (
    props: CustomRendererProps<{ display_name?: string; name: string; sharedFrom?: string }>,
  ) => {
    return (
      <NameWithSharedFrom sharedFrom={props.value?.sharedFrom}>
        <Tooltip
          title={'Name: ' + (props.value?.name || '')}
          enterDelay={300}
          placement='top-start'
        >
          <Link
            onClick={(e) => e.stopPropagation()}
            className={commonCss.link}
            to={RoutePage.PIPELINE_DETAILS_NO_VERSION.replace(
              ':' + RouteParams.pipelineId,
              props.id,
            )}
          >
            {props.value?.display_name || props.value?.name}
          </Link>
        </Tooltip>
      </NameWithSharedFrom>
    );
  };

  private _clearPaginationSelection = (): void => {
    this.setStateSafe({ selectedIds: [], selectedVersionIds: {} });
    this._updateDeleteButton([], {});
  };

  // selection changes passed in via "selectedIds" can be
  // (1) changes of selected pipeline ids, and will be stored in "this.state.selectedIds" or
  // (2) changes of selected pipeline version ids, and will be stored in "selectedVersionIds" with key "pipelineId"
  private _selectionChanged(pipelineId: string | undefined, selectedIds: string[]): void {
    let selectedPipelineIds = this.state.selectedIds || [];
    let selectedVersionIds = this.state.selectedVersionIds || {};
    if (pipelineId) {
      // Update selected pipeline version ids.
      selectedVersionIds = { ...selectedVersionIds, [pipelineId]: selectedIds || [] };
      this.setStateSafe({ selectedVersionIds });
    } else {
      // Update selected pipeline ids.
      selectedPipelineIds = selectedIds || [];
      this.setStateSafe({ selectedIds: selectedPipelineIds });
    }
    this._updateDeleteButton(selectedPipelineIds, selectedVersionIds);
  }

  private _updateDeleteButton(
    selectedPipelineIds: string[],
    selectedVersionIds: { [pipelineId: string]: string[] },
  ): void {
    const touchesForeign =
      selectedPipelineIds.some((id) => this._foreignPipelineIds.has(id)) ||
      Object.keys(selectedVersionIds).some(
        (id) => selectedVersionIds[id].length > 0 && this._foreignPipelineIds.has(id),
      );
    const nothingSelected =
      selectedPipelineIds.length < 1 && this._deepCountDictionary(selectedVersionIds) < 1;
    const actions = this.props.toolbarProps.actions;
    actions[ButtonKeys.DELETE_RUN] = {
      ...actions[ButtonKeys.DELETE_RUN],
      disabled: nothingSelected || touchesForeign,
      disabledTitle: touchesForeign ? DELETE_FOREIGN_TITLE : DELETE_SELECT_TITLE,
    };
    this.props.updateToolbar({ actions });
  }

  private _deepCountDictionary(dict: { [pipelineId: string]: string[] }): number {
    return Object.keys(dict).reduce((count, pipelineId) => count + dict[pipelineId].length, 0);
  }
}

export default PipelineList;
