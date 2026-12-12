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

import { NavigationProps } from 'src/lib/Navigation';
import * as React from 'react';
import { throwIfPaginationRestartRequired } from 'src/lib/Pagination';
import CustomTable, { Column, Row } from '../components/CustomTable';
import type { ToolbarActionMap } from 'src/lib/PageChromeTypes';
import { Toolbar } from '../components/shell/PageChrome';
import { ResourceTable } from '../components/tables/ResourceTable';
import { ListRequest } from '../lib/Apis';

import { logger, errorToMessage, formatDateString } from '../lib/Utils';
import { DialogProps } from '../components/Router';

interface BaseResponse {
  resources: BaseResource[];
  nextPageToken: string;
}

export interface BaseResource {
  id?: string;
  created_at?: Date;
  description?: string;
  name?: string;
  display_name?: string;
  error?: string;
  namespace?: string;
}

export interface ResourceSelectorProps extends NavigationProps {
  listApi: (...args: any[]) => Promise<BaseResponse>;
  columns: Column[];
  emptyMessage: string;
  filterLabel: string;
  initialSortColumn: any;
  selectionChanged: (selectedId: string, isCurrent?: () => boolean) => void;
  selectionCleared?: () => void;
  title?: string;
  hideTitle?: boolean;
  toolbarActionMap?: ToolbarActionMap;
  updateDialog: (dialogProps: DialogProps) => void;
}

interface ResourceSelectorState {
  resources: BaseResource[];
  rows: Row[];
  selectedIds: string[];
  toolbarActionMap: ToolbarActionMap;
}

class ResourceSelector extends React.Component<ResourceSelectorProps, ResourceSelectorState> {
  protected _isMounted = true;
  private _loadGeneration = 0;
  private _selectionGeneration = 0;

  constructor(props: any) {
    super(props);

    this.state = {
      resources: [],
      rows: [],
      selectedIds: [],
      toolbarActionMap: (props && props.toolbarActionMap) || {},
    };
  }

  public render(): React.JSX.Element {
    const { rows, selectedIds, toolbarActionMap } = this.state;
    const { columns, title, filterLabel, emptyMessage, initialSortColumn } = this.props;

    return (
      <React.Fragment>
        {title && (
          <Toolbar
            actions={toolbarActionMap}
            breadcrumbs={[]}
            pageTitle={this.props.hideTitle ? '' : title}
            topLevelToolbar={false}
          />
        )}

        <CustomTable
          renderTable={(table) => (
            <ResourceTable
              table={table}
              label={title || 'Resource choices'}
              singular='resource'
              plural='resources'
              getRowLabel={(row) =>
                row.otherFields[0]?.display_name || row.otherFields[0]?.name || row.id
              }
            />
          )}
          columns={columns}
          rows={rows}
          selectedIds={selectedIds}
          useRadioButtons={true}
          updateSelection={this._selectionChanged.bind(this)}
          filterLabel={filterLabel}
          initialSortColumn={initialSortColumn}
          reload={this._load.bind(this)}
          emptyMessage={emptyMessage}
        />
      </React.Fragment>
    );
  }

  public componentDidMount(): void {
    this._isMounted = true;
  }

  public componentWillUnmount(): void {
    this._isMounted = false;
    this._loadGeneration++;
  }

  protected setStateSafe(newState: Partial<ResourceSelectorState>, cb?: () => void): void {
    if (this._isMounted) {
      this.setState(newState as any, cb);
    }
  }

  protected _selectionChanged(selectedIds: string[]): void {
    const generation = ++this._selectionGeneration;
    if (Array.isArray(selectedIds) && selectedIds.length === 0) {
      this.setStateSafe({ selectedIds: [] });
      this.props.selectionCleared?.();
      return;
    }
    if (!Array.isArray(selectedIds) || selectedIds.length !== 1) {
      logger.error(`${selectedIds.length} resources were selected somehow`, selectedIds);
      return;
    }
    this.props.selectionChanged(
      selectedIds[0],
      () => this._isMounted && generation === this._selectionGeneration,
    );
    this.setStateSafe({ selectedIds });
  }

  protected async _load(request: ListRequest): Promise<string> {
    const generation = ++this._loadGeneration;
    let nextPageToken = '';
    try {
      const response = await this.props.listApi(
        request.pageToken,
        request.pageSize,
        request.sortBy,
        request.filter,
      );

      if (!this._isMounted || generation !== this._loadGeneration) return '';
      if (request.isCurrent?.() === false) return '';
      this.setStateSafe({
        resources: response.resources,
        rows: this._resourcesToRow(response.resources),
      });

      nextPageToken = response.nextPageToken;
    } catch (err) {
      if (request.isCurrent?.() === false) return '';
      await throwIfPaginationRestartRequired(err);
      request.onFailure?.();
      if (request.isCurrent?.() === false) return '';
      const errorMessage = await errorToMessage(err);
      if (!this._isMounted || generation !== this._loadGeneration) return '';
      if (request.isCurrent?.() === false) return '';
      this.props.updateDialog({
        buttons: [{ text: 'Dismiss' }],
        content: 'List request failed with:\n' + errorMessage,
        title: 'Error retrieving resources',
      });
      logger.error('Could not get requested list of resources', errorMessage);
    }
    return nextPageToken;
  }

  protected _resourcesToRow(resources: BaseResource[]): Row[] {
    return resources.map(
      (r) =>
        ({
          error: (r as any).error,
          id: r.id!,
          otherFields: [
            { display_name: r.display_name, name: r.name },
            r.description,
            formatDateString(r.created_at),
          ] as any,
        }) as Row,
    );
  }
}

export default ResourceSelector;
