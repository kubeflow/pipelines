/**
 * Copyright 2021 The Kubeflow Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

import { NavigationProps } from 'src/lib/Navigation';
import CustomTable, { Column, CustomRendererProps, Row, ExpandState } from './CustomTable';
import { NameTooltip } from './CustomTableNameColumn';
import * as React from 'react';
import { ResourceTable } from 'src/components/tables/ResourceTable';
import { throwIfPaginationRestartRequired } from 'src/lib/Pagination';
import { Link } from 'react-router';
import {
  V2ListExperimentsResponse,
  V2Experiment,
  V2ExperimentStorageState,
} from 'src/apisv2/experiment';
import { errorToMessage } from 'src/lib/Utils';
import { RoutePage, RouteParams } from './Router';
import { Apis, ExperimentSortKeys, ListRequest } from 'src/lib/Apis';
import { V2Filter, V2PredicateOperation } from 'src/apisv2/filter';
import { ExperimentRunPreview } from './runs/ExperimentRunPreview';
import { produce as immerProduce } from 'immer';
import 'src/components/runs/ExperimentWorkflows.css';

export interface ExperimentListProps extends NavigationProps {
  namespace?: string;
  scopeControl?: React.ReactNode;
  storageState?: V2ExperimentStorageState;
  onError: (message: string, error: Error) => void;
}

interface DisplayExperiment extends V2Experiment {
  error?: string;
  expandState?: ExpandState;
}

interface ExperimentListState {
  displayExperiments: DisplayExperiment[];
}

export class ExperimentList extends React.PureComponent<ExperimentListProps, ExperimentListState> {
  private _tableRef = React.createRef<CustomTable>();

  constructor(props: any) {
    super(props);

    this.state = {
      displayExperiments: [],
    };
  }

  public render(): React.JSX.Element {
    const columns: Column[] = [
      {
        customRenderer: this._nameCustomRenderer,
        flex: 1,
        label: 'Experiment name',
        sortKey: ExperimentSortKeys.NAME,
      },
      {
        flex: 2,
        label: 'Description',
        width: '35%',
      },
    ];

    const rows: Row[] = this.state.displayExperiments.map((exp) => {
      return {
        error: exp.error,
        expandState: exp.expandState,
        id: exp.experiment_id!,
        otherFields: [exp.display_name!, exp.description!],
      };
    });

    return (
      <div>
        <CustomTable
          filterActions={this.props.scopeControl}
          renderTable={(table) => (
            <ResourceTable
              table={table}
              label='Archived experiments'
              minWidth={820}
              singular='experiment'
              plural='experiments'
            />
          )}
          columns={columns}
          rows={rows}
          ref={this._tableRef}
          disableSelection={true}
          initialSortColumn={ExperimentSortKeys.CREATED_AT}
          reload={this._loadExperiments.bind(this)}
          toggleExpansion={this._toggleRowExpand.bind(this)}
          getExpandComponent={this._getExpandedExperimentComponent.bind(this)}
          filterLabel='Search experiments'
          emptyMessage='No archived experiments found.'
        />
      </div>
    );
  }

  public async refresh(): Promise<void> {
    if (this._tableRef.current) {
      await this._tableRef.current.reload();
    }
  }

  public _nameCustomRenderer: React.FC<CustomRendererProps<string>> = (
    props: CustomRendererProps<string>,
  ) => {
    return (
      <NameTooltip name={props.value || ''}>
        <Link
          className='kfp-workflow-link'
          onClick={(e) => e.stopPropagation()}
          to={RoutePage.EXPERIMENT_DETAILS.replace(
            ':' + RouteParams.experimentId,
            encodeURIComponent(props.id),
          )}
        >
          {props.value}
        </Link>
      </NameTooltip>
    );
  };

  protected async _loadExperiments(request: ListRequest): Promise<string> {
    let nextPageToken: string;
    let displayExperiments: DisplayExperiment[];

    if (this.props.storageState) {
      try {
        // Augment the request filter with the storage state predicate
        const filter = JSON.parse(
          decodeURIComponent(request.filter || '{"predicates": []}'),
        ) as V2Filter;
        filter.predicates = (filter.predicates || []).concat([
          {
            key: 'storage_state',
            // Use EQUALS ARCHIVED or NOT EQUALS ARCHIVED to account for cases where the field
            // is missing, in which case it should be counted as available.
            operation:
              this.props.storageState === V2ExperimentStorageState.ARCHIVED
                ? V2PredicateOperation.EQUALS
                : V2PredicateOperation.NOT_EQUALS,
            string_value: V2ExperimentStorageState.ARCHIVED.toString(),
          },
        ]);
        request.filter = encodeURIComponent(JSON.stringify(filter));
      } catch (err) {
        const error = new Error(await errorToMessage(err));
        this.props.onError('Error: failed to parse request filter: ', error);
        return '';
      }
    }

    try {
      let response: V2ListExperimentsResponse;
      response = await Apis.experimentServiceApiV2.listExperiments(
        request.pageToken,
        request.pageSize,
        request.sortBy,
        request.filter,
        this.props.namespace || undefined,
      );
      nextPageToken = response.next_page_token || '';
      displayExperiments = response.experiments || [];
      displayExperiments.forEach((exp) => (exp.expandState = ExpandState.COLLAPSED));
      if (request.isCurrent?.() === false) return '';
      this.setState({ displayExperiments });
    } catch (err) {
      if (request.isCurrent?.() === false) return '';
      await throwIfPaginationRestartRequired(err);
      request.onFailure?.();
      if (request.isCurrent?.() === false) return '';
      const error = new Error(await errorToMessage(err));
      if (request.isCurrent?.() === false) return '';
      this.props.onError('Error: failed to list experiments: ', error);
      return '';
    }

    return nextPageToken;
  }

  private _toggleRowExpand(rowIndex: number): void {
    const displayExperiments = immerProduce(this.state.displayExperiments, (draft) => {
      draft[rowIndex].expandState =
        draft[rowIndex].expandState === ExpandState.COLLAPSED
          ? ExpandState.EXPANDED
          : ExpandState.COLLAPSED;
    });

    this.setState({ displayExperiments });
  }

  private _getExpandedExperimentComponent(experimentIndex: number): React.JSX.Element {
    const experiment = this.state.displayExperiments[experimentIndex];
    return (
      <ExperimentRunPreview
        key={`${experiment.experiment_id}:${this.props.storageState}`}
        experimentId={experiment.experiment_id!}
        archived={this.props.storageState === V2ExperimentStorageState.ARCHIVED}
      />
    );
  }
}

export default ExperimentList;
