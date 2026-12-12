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

import { NameTooltip } from 'src/components/CustomTableNameColumn';
import { throwIfPaginationRestartRequired } from 'src/lib/Pagination';
import { PageContainer } from 'src/components/layout/PageContainer';
import * as React from 'react';
import { ResourceTable } from 'src/components/tables/ResourceTable';
import Buttons from 'src/lib/Buttons';
import CustomTable, {
  Column,
  Row,
  ExpandState,
  CustomRendererProps,
} from 'src/components/CustomTable';
import { ExperimentRunPreview } from 'src/components/runs/ExperimentRunPreview';
import { produce as immerProduce } from 'immer';
import {
  V2ListExperimentsResponse,
  V2Experiment,
  V2ExperimentStorageState,
} from 'src/apisv2/experiment';
import { V2Filter, V2PredicateOperation } from 'src/apisv2/filter';
import { V2Run, V2RunStorageState } from 'src/apisv2/run';
import { Apis, ExperimentSortKeys, ListRequest, RunSortKeys } from 'src/lib/Apis';
import { Link } from 'react-router';
import { Page, PageProps } from './Page';
import { RoutePageFactory } from 'src/components/Router';
import { ToolbarProps } from 'src/lib/PageChromeTypes';

import { errorToMessage, logger } from 'src/lib/Utils';
import { RecentRunHealth } from 'src/components/runs/RecentRunHealth';
import { NamespaceContext } from 'src/lib/KubeflowClient';
import 'src/components/runs/ExperimentWorkflows.css';

import { DateListFilter } from 'src/components/tables/ColumnFilter';

interface DisplayExperiment extends V2Experiment {
  last5Runs?: V2Run[];
  error?: string;
  expandState?: ExpandState;
}

interface ExperimentListState {
  displayExperiments: DisplayExperiment[];
}

export class ExperimentList extends Page<
  { namespace?: string; scopeControl?: React.ReactNode },
  ExperimentListState
> {
  private _tableRef = React.createRef<CustomTable>();

  constructor(props: any) {
    super(props);

    this.state = {
      displayExperiments: [],
    };
  }

  public getInitialToolbarState(): ToolbarProps {
    const buttons = new Buttons(this.props, this.refresh.bind(this));
    return {
      actions: buttons.newExperiment().refresh(this.refresh.bind(this)).getToolbarActionMap(),
      breadcrumbs: [],
      pageTitle: 'Experiments',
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
      {
        customRenderer: this._last5RunsCustomRenderer,
        flex: 1,
        label: 'Recent runs · up to 5',
        width: 240,
        sortKey: ExperimentSortKeys.LAST_RUN_CREATED_AT,
      },
    ];

    const rows: Row[] = this.state.displayExperiments.map((exp) => {
      return {
        error: exp.error,
        expandState: exp.expandState,
        id: exp.experiment_id!,
        otherFields: [
          exp.display_name!,
          exp.description!,
          exp.expandState === ExpandState.EXPANDED ? undefined : exp.last5Runs,
        ],
      };
    });

    return (
      <PageContainer variant='canvas' className='kfp-workflow-page'>
        <DateListFilter label='Recent activity' field='last_run_created_at'>
          {(date) => (
            <CustomTable
              filterActions={this.props.scopeControl}
              filterPredicates={date.predicates}
              renderTable={(table) => (
                <ResourceTable
                  table={{
                    ...table,
                    emptyMessage: date.active
                      ? 'No results match the selected filters.'
                      : table.emptyMessage,
                  }}
                  headerActions={{ last_run_created_at: date.control }}
                  activeFilters={date.chip}
                  label='Experiments'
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
              reload={this._reload.bind(this)}
              toggleExpansion={this._toggleRowExpand.bind(this)}
              getExpandComponent={this._getExpandedExperimentComponent.bind(this)}
              filterLabel='Search experiments'
              emptyMessage='No experiments found. Click "Create experiment" to start.'
            />
          )}
        </DateListFilter>
      </PageContainer>
    );
  }

  public async refresh(): Promise<void> {
    if (this._tableRef.current) {
      this.clearBanner();
      await this._tableRef.current.reload();
    }
  }

  public _nameCustomRenderer: React.FC<CustomRendererProps<string>> = (
    props: CustomRendererProps<string>,
  ) => {
    return (
      <NameTooltip name={props.value || props.id}>
        <Link
          className='kfp-workflow-link'
          title={props.value || ''}
          data-testid='experiment-name-link'
          data-experiment-id={props.id}
          data-experiment-name={props.value || ''}
          onClick={(e) => e.stopPropagation()}
          to={RoutePageFactory.experimentDetails(props.id)}
        >
          {props.value}
        </Link>
      </NameTooltip>
    );
  };

  public _last5RunsCustomRenderer: React.FC<CustomRendererProps<V2Run[]>> = (
    props: CustomRendererProps<V2Run[]>,
  ) => {
    return props.value ? <RecentRunHealth runs={props.value} /> : null;
  };

  private async _reload(request: ListRequest): Promise<string> {
    // Fetch the list of experiments
    let response: V2ListExperimentsResponse;
    let displayExperiments: DisplayExperiment[];
    try {
      // This ExperimentList page is used as the "All experiments" tab
      // inside ExperimentAndRuns. Here we only list unarchived experiments.
      // Archived experiments are listed in "Archive" page.
      const filter = JSON.parse(
        decodeURIComponent(request.filter || '{"predicates": []}'),
      ) as V2Filter;
      filter.predicates = (filter.predicates || []).concat([
        {
          key: 'storage_state',
          operation: V2PredicateOperation.NOT_EQUALS,
          string_value: V2ExperimentStorageState.ARCHIVED.toString(),
        },
      ]);
      request.filter = encodeURIComponent(JSON.stringify(filter));
      response = await Apis.experimentServiceApiV2.listExperiments(
        request.pageToken,
        request.pageSize,
        request.sortBy,
        request.filter,
        this.props.namespace || undefined,
      );
      displayExperiments = response.experiments || [];
      displayExperiments.forEach((exp) => (exp.expandState = ExpandState.COLLAPSED));
    } catch (err) {
      if (request.isCurrent?.() === false) return '';
      await throwIfPaginationRestartRequired(err);
      request.onFailure?.();
      if (request.isCurrent?.() === false) return '';

      const error = err instanceof Error ? err : new Error(await errorToMessage(err));
      await this.showPageError('Error: failed to retrieve list of experiments.', error);
      // No point in continuing if we couldn't retrieve any experiments.
      return '';
    }

    // Fetch and set last 5 runs' statuses for each experiment
    await Promise.all(
      displayExperiments.map(async (experiment) => {
        // TODO: should we aggregate errors here? What if they fail for different reasons?
        try {
          const listRunsResponse = await Apis.runServiceApiV2.listRuns(
            undefined,
            experiment.experiment_id,
            undefined /* pageToken */,
            5 /* pageSize */,
            RunSortKeys.CREATED_AT + ' desc',
            encodeURIComponent(
              JSON.stringify({
                predicates: [
                  {
                    key: 'storage_state',
                    operation: V2PredicateOperation.NOT_EQUALS,
                    string_value: V2RunStorageState.ARCHIVED.toString(),
                  },
                ],
              } as V2Filter),
            ),
            /* skip_count */ true, // this page never displays the total run count
          );
          experiment.last5Runs = listRunsResponse.runs || [];
        } catch (err) {
          experiment.error = 'Failed to load the last 5 runs of this experiment';
          logger.error(
            `Error: failed to retrieve run statuses for experiment: ${experiment.display_name}.`,
            err,
          );
        }
      }),
    );

    if (request.isCurrent?.() === false) return '';
    this.setStateSafe({ displayExperiments });
    return response.next_page_token || '';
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
        experimentId={experiment.experiment_id!}
        runs={experiment.last5Runs}
        error={experiment.error}
      />
    );
  }
}

const ExperimentListWithContext: React.FC<PageProps & { scopeControl?: React.ReactNode }> = (
  props,
) => {
  const namespace = React.useContext(NamespaceContext);
  return <ExperimentList key={namespace} {...props} namespace={namespace} />;
};

export default ExperimentListWithContext;
