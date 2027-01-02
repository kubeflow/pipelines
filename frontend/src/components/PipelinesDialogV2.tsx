/*
 * Copyright 2023 The Kubeflow Authors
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

import * as React from 'react';
import { classes } from 'typestyle';
import { padding, commonCss } from 'src/Css';
import ResourceSelector from 'src/pages/ResourceSelector';
import { Apis, PipelineSortKeys } from 'src/lib/Apis';
import { Column } from './CustomTable';
import { V2Pipeline } from 'src/apisv2/pipeline';
import Buttons from 'src/lib/Buttons';
import { PageProps } from 'src/pages/Page';
import MD2Tabs from 'src/atoms/MD2Tabs';
import Toolbar, { ToolbarActionMap } from 'src/components/Toolbar';
import { PipelineTabsHeaders, PipelineTabsTooltips } from 'src/pages/PrivateAndSharedPipelines';
import { BuildInfoContext } from 'src/lib/BuildInfo';
import { convertPipelineToResource } from 'src/lib/ResourceConverter';
import { getSharedFromNamespace, PipelineNameWithOwner } from 'src/components/PipelineSharing';

import { Button, Dialog, DialogActions, DialogContent } from '@mui/material';

enum NamespacedAndSharedTab {
  NAMESPACED = 0,
  SHARED = 1,
}

export interface PipelinesDialogV2Props extends PageProps {
  open: boolean;
  selectorDialog: string;
  onClose: (confirmed: boolean, selectedPipeline?: V2Pipeline) => void;
  namespace: string | undefined; // use context or make it optional?
  pipelineSelectorColumns: Column[];
  toolbarActionMap?: ToolbarActionMap;
  // Lists pipelines shared into the namespace in the private tab. Leave unset where the selected
  // pipeline must be owned, such as when uploading a version.
  includeSharedPipelines?: boolean;
}

const PipelinesDialogV2: React.FC<PipelinesDialogV2Props> = (props): React.JSX.Element | null => {
  const buildInfo = React.useContext(BuildInfoContext);
  const [view, setView] = React.useState(NamespacedAndSharedTab.NAMESPACED);
  const listNamespace =
    buildInfo?.apiServerMultiUser && view === NamespacedAndSharedTab.NAMESPACED
      ? props.namespace
      : undefined;
  const includeShared = !!listNamespace && !!props.includeSharedPipelines;
  // A selection only counts for the listing it was made in, so switching the tab or the namespace
  // (even while a pipeline is still being fetched) never confirms a pipeline from another list.
  const listingKey = `${view}:${listNamespace ?? ''}`;
  const [selection, setSelection] = React.useState<{ listingKey: string; pipeline?: V2Pipeline }>({
    listingKey,
  });
  if (selection.listingKey !== listingKey) setSelection({ listingKey });
  const unconfirmedSelectedPipeline = selection.pipeline;
  const { pipelineSelectorColumns } = props;
  const columns = React.useMemo(
    () =>
      includeShared
        ? pipelineSelectorColumns.map((column) =>
            column.sortKey === PipelineSortKeys.DISPLAY_NAME
              ? { ...column, flex: 2, customRenderer: PipelineNameWithOwner }
              : column,
          )
        : pipelineSelectorColumns,
    [includeShared, pipelineSelectorColumns],
  );

  function getPipelinesList(): React.JSX.Element {
    return (
      <ResourceSelector
        key={listingKey}
        {...props}
        filterLabel='Filter pipelines'
        listApi={async (
          page_token?: string,
          page_size?: number,
          sort_by?: string,
          filter?: string,
        ) => {
          const response = await Apis.pipelineServiceApiV2.listPipelines(
            listNamespace,
            page_token,
            page_size,
            sort_by,
            filter,
            includeShared ? true : undefined,
          );
          return {
            nextPageToken: response.next_page_token || '',
            resources:
              response.pipelines?.map((p) => ({
                ...convertPipelineToResource(p),
                sharedFrom: includeShared ? getSharedFromNamespace(p, listNamespace) : undefined,
              })) || [],
          };
        }}
        columns={columns}
        emptyMessage='No pipelines found. Upload a pipeline and then try again.'
        initialSortColumn={PipelineSortKeys.CREATED_AT}
        selectionCleared={() => setSelection({ listingKey })}
        selectionChanged={async (selectedId: string, isCurrent?: () => boolean) => {
          setSelection({ listingKey });
          const selectedPipeline = await Apis.pipelineServiceApiV2.getPipeline(selectedId);
          if (isCurrent?.() === false) return;
          setSelection({ listingKey, pipeline: selectedPipeline });
        }}
      />
    );
  }

  function getTabs(): React.JSX.Element | null {
    if (!buildInfo?.apiServerMultiUser) {
      return null;
    }

    return (
      <MD2Tabs
        tabs={[
          {
            header: PipelineTabsHeaders.PRIVATE,
            tooltip: PipelineTabsTooltips.PRIVATE,
          },
          {
            header: PipelineTabsHeaders.SHARED,
            tooltip: PipelineTabsTooltips.SHARED,
          },
        ]}
        selectedTab={view}
        onSwitch={tabSwitched}
      />
    );
  }

  function tabSwitched(newTab: NamespacedAndSharedTab): void {
    setSelection({ listingKey });
    setView(newTab);
  }

  function closeAndResetState(): void {
    props.onClose(false);
    setSelection({ listingKey });
    setView(NamespacedAndSharedTab.NAMESPACED);
  }

  const getToolbar = (): React.JSX.Element => {
    let actions = new Buttons(props, () => {}).getToolbarActionMap();
    if (props.toolbarActionMap) {
      actions = props.toolbarActionMap;
    }
    return <Toolbar actions={actions} breadcrumbs={[]} pageTitle={'Choose a pipeline'} />;
  };

  return (
    <Dialog
      open={props.open}
      classes={{ paper: props.selectorDialog }}
      onClose={() => closeAndResetState()}
      slotProps={{ paper: { id: 'pipelineSelectorDialog' } }}
    >
      <DialogContent>
        {getToolbar()}
        <div className={classes(commonCss.page, padding(20, 't'))}>
          {getTabs()}

          {view === NamespacedAndSharedTab.NAMESPACED && getPipelinesList()}
          {view === NamespacedAndSharedTab.SHARED && getPipelinesList()}
        </div>
      </DialogContent>
      <DialogActions>
        <Button
          id='cancelPipelineSelectionBtn'
          onClick={() => closeAndResetState()}
          color='secondary'
        >
          Cancel
        </Button>
        <Button
          id='usePipelineBtn'
          onClick={() => props.onClose(true, unconfirmedSelectedPipeline)}
          color='secondary'
          disabled={!unconfirmedSelectedPipeline}
        >
          Use this pipeline
        </Button>
      </DialogActions>
    </Dialog>
  );
};

export default PipelinesDialogV2;
