// Copyright 2021 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import { NavigationProps } from 'src/lib/Navigation';
import {
  MouseEvent as ReactMouseEvent,
  lazy,
  Suspense,
  useCallback,
  useContext,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { isEqual } from 'lodash';
import { V2Experiment } from 'src/apisv2/experiment';
import { PipelineSpec } from 'src/generated/pipeline_spec';
import { queryKeys } from 'src/hooks/queryKeys';
import { preserveDeepEqualData } from 'src/lib/v2/QueryUtils';
import {
  PipelineTaskTaskType,
  V2PipelineTask,
  V2Run,
  V2RuntimeState,
  V2RunStorageState,
} from 'src/apisv2/run';
import MD2Tabs from 'src/atoms/MD2Tabs';
import Banner from 'src/components/Banner';
import DetailsTable from 'src/components/DetailsTable';
import { PipelineSpecTabContent } from 'src/components/PipelineSpecTabContent';
import { QUERY_PARAMS, RoutePage, RouteParams } from 'src/components/Router';
import SidePanel from 'src/components/SidePanel';
import { RuntimeNodeDetailsV2 } from 'src/components/tabs/RuntimeNodeDetailsV2';
import { ToolbarProps } from 'src/components/Toolbar';
import { commonCss, padding } from 'src/Css';
import { Apis, Capability } from 'src/lib/Apis';
import { BuildInfoContext, Capabilities, getCapability } from 'src/lib/BuildInfo';
import Buttons, { ButtonKeys } from 'src/lib/Buttons';
import { KeyValue } from 'src/lib/DetailsTableTypes';
import { hasFinishedV2, statusProtoMap } from 'src/lib/StatusUtils';
import { formatDateString, getRunDurationV2 } from 'src/lib/Utils';
import { URLParser } from 'src/lib/URLParser';
import {
  buildRuntimeFlowContext,
  convertSubDagToRuntimeFlowElements,
  createRuntimeLayerResolver,
  getNodeRuntimeInfo,
  getTaskRuntimeLayers,
  reconcileRuntimeFlowElements,
} from 'src/lib/v2/DynamicFlow';
import { isTaskFinished } from 'src/lib/v2/RuntimeArtifactUtils';
import type { LayerFlowElement, PipelineFlowElement } from 'src/lib/v2/FlowTypes';
import { getTaskDisplayName, listAllRunTasks } from 'src/lib/v2/RunTaskUtils';
import {
  convertFlowElements,
  getNodeName,
  getTaskNodeKey,
  NodeTypeNames,
} from 'src/lib/v2/StaticFlow';
import { NamespaceContext } from 'src/lib/KubeflowClient';
import { classes } from 'typestyle';

import { PageProps } from './Page';
import { statusToIcon } from './StatusV2';
import DagCanvas from './v2/DagCanvas';

const QUERY_STALE_TIME = 10000; // 10000 milliseconds == 10 seconds.
const QUERY_REFETCH_INTERVAL = 10000; // 10000 milliseconds == 10 seconds.
const MAX_TERMINAL_TASK_RECONCILIATION_ATTEMPTS = 3;
const TAB_NAMES = ['Graph', 'Timeline', 'Detail', 'Pipeline Spec'];
const RunTimeline = lazy(() => import('./v2/RunTimeline'));
const ROOT_LAYERS = ['root'];

interface RunDetailsV2Info {
  onRetryStarted?: () => void;
  pipeline_job: string;
  parsedPipelineSpec: PipelineSpec;
  retryTaskState?: RunTaskRetryState;
  run: V2Run;
  runRefreshError?: Error | null;
}

export interface RunTaskRetryState {
  preRetryTasks?: V2PipelineTask[];
  version: number;
}

interface SelectedNodeState extends LayerFlowElement {
  linkedTaskId?: string;
  navigationError?: string;
}

interface TerminalTaskReconciliation {
  dataUpdateBaseline: number;
  errorUpdateBaseline: number;
  retryRefreshVersion: number;
  runId: string;
}

interface TaskReconciliationQueryState {
  data?: V2PipelineTask[];
  dataUpdateCount: number;
  error: unknown | null;
  errorUpdateCount: number;
}

function evaluateTerminalTaskReconciliation(
  queryState: TaskReconciliationQueryState,
  reconciliation: TerminalTaskReconciliation | null,
  runId: string,
  retryRefreshVersion: number,
  preRetryTasks: V2PipelineTask[] | undefined,
): { completedAttemptCount: number; hasBaseline: boolean; needsReconciliation: boolean } {
  const reconciliationMatchesCurrentQuery =
    reconciliation?.runId === runId && reconciliation.retryRefreshVersion === retryRefreshVersion;
  const dataUpdateBaseline = reconciliationMatchesCurrentQuery
    ? reconciliation.dataUpdateBaseline
    : retryRefreshVersion > 0
      ? 0
      : undefined;
  const errorUpdateBaseline = reconciliationMatchesCurrentQuery
    ? reconciliation.errorUpdateBaseline
    : retryRefreshVersion > 0
      ? 0
      : undefined;
  if (dataUpdateBaseline === undefined || errorUpdateBaseline === undefined) {
    return { completedAttemptCount: 0, hasBaseline: false, needsReconciliation: true };
  }
  return {
    completedAttemptCount:
      Math.max(0, queryState.dataUpdateCount - dataUpdateBaseline) +
      Math.max(0, queryState.errorUpdateCount - errorUpdateBaseline),
    hasBaseline: true,
    needsReconciliation:
      queryState.error !== null ||
      queryState.data === undefined ||
      queryState.data.some((task) => !isTaskFinished(task.state)) ||
      (retryRefreshVersion > 0 &&
        (preRetryTasks === undefined || isEqual(queryState.data, preRetryTasks))),
  };
}

export type RunDetailsV2Params = {
  [RouteParams.runId]: string;
};

export type RunDetailsV2Props = RunDetailsV2Info & PageProps & NavigationProps<RunDetailsV2Params>;

export function RunDetailsV2(props: RunDetailsV2Props) {
  const { onRetryStarted, updateToolbar } = props;
  const { updateBanner } = props;
  const runId = props.params[RouteParams.runId];
  const run = props.run;
  const selectedNamespace = useContext(NamespaceContext);
  const pipelineJobStr = props.pipeline_job;
  const pipelineSpec = props.parsedPipelineSpec;
  const initialElements = useMemo(() => convertFlowElements(pipelineSpec), [pipelineSpec]);

  const [flowElements, setFlowElements] = useState(initialElements);
  const layers = ROOT_LAYERS;
  const [selectedTab, setSelectedTab] = useState(0);
  const tabParam = new URLSearchParams(props.location.search).get('tab');
  const activeTab = tabParam === 'timeline' || tabParam === 'waterfall' ? 1 : selectedTab;
  const switchTab = (tab: number) => {
    setSelectedTab(tab === 1 ? 0 : tab);
    const search = new URLSearchParams(props.location.search);
    if (tab === 1) search.set('tab', 'timeline');
    else search.delete('tab');
    props.navigate(
      { pathname: props.location.pathname, search: search.toString() },
      { replace: true },
    );
  };
  const [selectedNodeState, setSelectedNodeState] = useState<SelectedNodeState | null>(null);
  const [, forceUpdate] = useState();
  const runIsTerminal = hasFinishedV2(run.state);
  const retryRefreshVersion = props.retryTaskState?.version || 0;
  const preRetryTasks = props.retryTaskState?.preRetryTasks;
  const previousRunStatus = useRef({ runId, isTerminal: runIsTerminal });
  const appliedLinkedTaskId = useRef<string | null>(null);
  const fallbackGraphActive = useRef(false);
  const [terminalTaskSnapshot, setTerminalTaskSnapshot] = useState<{
    retryRefreshVersion: number;
    runId: string;
  } | null>(null);
  const queryClient = useQueryClient();
  const taskQueryKey = useMemo(
    () => queryKeys.runTasks(runId, retryRefreshVersion || undefined),
    [retryRefreshVersion, runId],
  );
  const terminalTaskReconciliation = useRef<TerminalTaskReconciliation | null>(
    runIsTerminal
      ? {
          dataUpdateBaseline: queryClient.getQueryState(taskQueryKey)?.dataUpdateCount || 0,
          errorUpdateBaseline: queryClient.getQueryState(taskQueryKey)?.errorUpdateCount || 0,
          retryRefreshVersion,
          runId,
        }
      : null,
  );

  const {
    isSuccess,
    isError,
    error,
    data: tasks,
    refetch: refetchTasks,
  } = useQuery<V2PipelineTask[], Error>({
    queryKey: taskQueryKey,
    queryFn: () => listAllRunTasks(runId),
    placeholderData: (previousTasks) => previousTasks,
    structuralSharing: preserveDeepEqualData,
    staleTime: QUERY_STALE_TIME,
    refetchInterval: (query) => {
      if (!runIsTerminal) {
        return QUERY_REFETCH_INTERVAL;
      }
      const evaluation = evaluateTerminalTaskReconciliation(
        query.state,
        terminalTaskReconciliation.current,
        runId,
        retryRefreshVersion,
        preRetryTasks,
      );
      if (!evaluation.hasBaseline) {
        return false;
      }
      // Count accepted data and terminal errors. Cancelled requests update neither counter, while
      // persistent failures must still consume this bounded reconciliation budget.
      if (evaluation.completedAttemptCount === 0) {
        return QUERY_REFETCH_INTERVAL;
      }
      return evaluation.completedAttemptCount < MAX_TERMINAL_TASK_RECONCILIATION_ATTEMPTS &&
        evaluation.needsReconciliation
        ? QUERY_REFETCH_INTERVAL
        : false;
    },
    // Terminal run data can arrive while the cached task snapshot is still fresh. Always verify
    // task state on a terminal mount instead of preserving a potentially running graph forever.
    refetchOnMount: retryRefreshVersion > 0 || runIsTerminal ? 'always' : true,
  });

  useLayoutEffect(() => {
    const queryCache = queryClient.getQueryCache();
    const taskQuery = queryCache.find({ exact: true, queryKey: taskQueryKey });
    if (!taskQuery) {
      return undefined;
    }
    return queryCache.subscribe((event) => {
      if (
        !runIsTerminal ||
        event.type !== 'updated' ||
        event.query !== taskQuery ||
        (event.action.type !== 'success' && event.action.type !== 'error')
      ) {
        return;
      }
      const evaluation = evaluateTerminalTaskReconciliation(
        event.query.state as TaskReconciliationQueryState,
        terminalTaskReconciliation.current,
        runId,
        retryRefreshVersion,
        preRetryTasks,
      );
      if (!evaluation.hasBaseline) {
        return;
      }
      const reconciliationComplete =
        evaluation.completedAttemptCount > 0 &&
        (evaluation.completedAttemptCount >= MAX_TERMINAL_TASK_RECONCILIATION_ATTEMPTS ||
          !evaluation.needsReconciliation);
      setTerminalTaskSnapshot(reconciliationComplete ? { retryRefreshVersion, runId } : null);
    });
  }, [preRetryTasks, queryClient, retryRefreshVersion, runId, runIsTerminal, taskQueryKey]);

  const runtimeTaskSnapshotIsTerminal =
    runIsTerminal &&
    terminalTaskSnapshot?.runId === runId &&
    terminalTaskSnapshot.retryRefreshVersion === retryRefreshVersion;
  const runtimeTaskSnapshotCompletedSuccessfully =
    runtimeTaskSnapshotIsTerminal && run.state === V2RuntimeState.SUCCEEDED;

  // The terminal run update stops active polling. Capture an operation-scoped baseline before the
  // first reconciliation fetch so the interval can accept a few eventually consistent snapshots
  // without depending on this query's lifetime update count.
  useEffect(() => {
    const previousStatus = previousRunStatus.current;
    previousRunStatus.current = { runId, isTerminal: runIsTerminal };

    if (previousStatus.runId === runId && !previousStatus.isTerminal && runIsTerminal) {
      terminalTaskReconciliation.current = {
        dataUpdateBaseline: queryClient.getQueryState(taskQueryKey)?.dataUpdateCount || 0,
        errorUpdateBaseline: queryClient.getQueryState(taskQueryKey)?.errorUpdateCount || 0,
        retryRefreshVersion,
        runId,
      };
      void refetchTasks();
    } else if (!runIsTerminal) {
      terminalTaskReconciliation.current = null;
    }
  }, [queryClient, refetchTasks, retryRefreshVersion, runId, runIsTerminal, taskQueryKey]);

  // Retrieves experiment detail.
  const experimentId = run.experiment_id || null;
  const {
    data: experiment,
    isError: experimentIsError,
    error: experimentError,
  } = useQuery<V2Experiment, Error>({
    queryKey: queryKeys.runDetailsV2Experiment(runId, experimentId),
    queryFn: () => getExperiment(experimentId),
  });
  const namespace = experiment?.namespace || selectedNamespace;
  const linkedTaskId = new URLParser(props).get(QUERY_PARAMS.taskId);
  const { location, navigate } = props;
  const clearLinkedTaskQuery = useCallback(() => {
    if (!linkedTaskId) {
      return;
    }
    appliedLinkedTaskId.current = null;
    const search = new URLSearchParams(location.search);
    search.delete(QUERY_PARAMS.taskId);
    const nextSearch = search.toString();
    navigate(
      {
        pathname: location.pathname,
        hash: location.hash,
        search: nextSearch ? `?${nextSearch}` : '',
      },
      { replace: true, state: location.state },
    );
  }, [linkedTaskId, navigate, location]);

  // Query errors take precedence over experiment errors; clear only after both recover.
  useEffect(() => {
    if (isError && error) {
      updateBanner({
        message: 'Cannot get tasks for this run. Refresh the page to try again.',
        additionalInfo: error.message,
        mode: 'error',
      });
    } else if (experimentIsError && experimentError) {
      updateBanner({
        message: 'Error: failed to retrieve experiment details.',
        additionalInfo: experimentError.message,
        mode: 'warning',
      });
    } else if (isSuccess) {
      updateBanner({});
    }
  }, [isError, isSuccess, error, experimentIsError, experimentError, updateBanner]);

  const restoreFallbackGraph = useCallback(() => {
    if (!fallbackGraphActive.current) {
      return false;
    }
    fallbackGraphActive.current = false;
    setFlowElements(initialElements);
    setSelectedNodeState(null);
    return true;
  }, [initialElements]);

  const runtimeFlowContext = useMemo(
    () =>
      buildRuntimeFlowContext(
        layers,
        tasks || [],
        runtimeTaskSnapshotIsTerminal,
        runtimeTaskSnapshotCompletedSuccessfully,
      ),
    [layers, runtimeTaskSnapshotCompletedSuccessfully, runtimeTaskSnapshotIsTerminal, tasks],
  );

  const dynamicFlowElements = useMemo(() => {
    if (!tasks) {
      return flowElements;
    }

    return reconcileRuntimeFlowElements(layers, flowElements, tasks, runtimeFlowContext);
  }, [flowElements, layers, runtimeFlowContext, tasks]);

  const getSubDagElements = useMemo(
    () =>
      createRuntimeLayerResolver(
        pipelineSpec,
        tasks || [],
        runtimeTaskSnapshotIsTerminal,
        runtimeTaskSnapshotCompletedSuccessfully,
      ),
    [pipelineSpec, tasks, runtimeTaskSnapshotIsTerminal, runtimeTaskSnapshotCompletedSuccessfully],
  );

  const linkedTask = tasks?.find((task) => task.task_id === linkedTaskId);
  useEffect(() => {
    if (!linkedTaskId) {
      appliedLinkedTaskId.current = null;
      restoreFallbackGraph();
      return;
    }
    if (!linkedTask) {
      if (appliedLinkedTaskId.current !== linkedTaskId) {
        appliedLinkedTaskId.current = null;
        restoreFallbackGraph();
      }
      return;
    }
    if (appliedLinkedTaskId.current === linkedTaskId && !fallbackGraphActive.current) {
      return;
    }

    // External URL navigation resolves the real task instance for inline selection.
    // Keep the root graph visible; the canvas expands the target's ancestors.
    const resolvedTargetLayers = getTaskRuntimeLayers(linkedTask, tasks || []);
    let targetLayers = resolvedTargetLayers || ['root'];
    let targetElements: PipelineFlowElement[];
    const targetNodeId = getTaskNodeKey(linkedTask.name || linkedTask.task_id || 'task');
    let targetElement: PipelineFlowElement;
    let navigationError: string | undefined;
    try {
      if (!resolvedTargetLayers) {
        throw new Error(
          'Task ancestry is incomplete, so its nested loop context cannot be determined safely.',
        );
      }
      targetElements = convertSubDagToRuntimeFlowElements(
        pipelineSpec,
        targetLayers,
        tasks || [],
        runtimeTaskSnapshotIsTerminal,
        runtimeTaskSnapshotCompletedSuccessfully,
      );
      fallbackGraphActive.current = false;
      targetElement =
        targetElements.find((element) => element.id === targetNodeId) ||
        buildLinkedTaskElement(linkedTask);
    } catch (error) {
      fallbackGraphActive.current = true;
      targetLayers = ['root'];
      targetElement = buildLinkedTaskElement(linkedTask);
      targetElements = [targetElement];
      navigationError = error instanceof Error ? error.message : String(error);
    }
    appliedLinkedTaskId.current = linkedTaskId;
    setFlowElements(navigationError ? targetElements : initialElements);
    setSelectedNodeState({
      element: targetElement,
      layers: targetLayers,
      linkedTaskId,
      navigationError,
    });
  }, [
    initialElements,
    linkedTask,
    linkedTaskId,
    pipelineSpec,
    restoreFallbackGraph,
    runtimeTaskSnapshotCompletedSuccessfully,
    runtimeTaskSnapshotIsTerminal,
    tasks,
  ]);

  const linkedSelectionMatchesUrl =
    !selectedNodeState?.linkedTaskId || selectedNodeState.linkedTaskId === linkedTaskId;
  const graphNavigationError =
    selectedNodeState?.linkedTaskId === linkedTaskId
      ? selectedNodeState?.navigationError
      : undefined;
  const linkedTargetIsResolved = !linkedTaskId || !tasks || !!linkedTask;
  const activeSelection =
    linkedSelectionMatchesUrl && linkedTargetIsResolved ? selectedNodeState : null;
  const activeSelectedNode = activeSelection?.element ?? null;
  const activeLayers = activeSelection?.layers ?? layers;
  const selectedNodeRuntimeInfo = useMemo(() => {
    const linkedTaskNodeId = linkedTask
      ? getTaskNodeKey(linkedTask.name || linkedTask.task_id || 'task')
      : undefined;
    if (
      linkedTask &&
      selectedNodeState?.linkedTaskId &&
      activeSelectedNode?.id === linkedTaskNodeId
    ) {
      return { task: linkedTask };
    }
    return getNodeRuntimeInfo(activeSelectedNode, tasks || [], activeLayers);
  }, [activeSelectedNode, activeLayers, linkedTask, selectedNodeState?.linkedTaskId, tasks]);

  const onElementSelection = (_event: ReactMouseEvent, selection: LayerFlowElement) => {
    const restoredFallbackGraph = restoreFallbackGraph();
    clearLinkedTaskQuery();
    if (!restoredFallbackGraph) {
      setSelectedNodeState(selection);
    }
  };

  const closeNodeDetails = () => {
    const restoredFallbackGraph = restoreFallbackGraph();
    clearLinkedTaskQuery();
    if (!restoredFallbackGraph) {
      setSelectedNodeState(null);
    }
  };

  // Update page title and experiment information.
  useEffect(() => {
    updateToolBar(run, experiment, updateToolbar);
  }, [run, experiment, updateToolbar]);

  // Update buttons for managing runs.
  const [buttons] = useState(new Buttons(props, () => forceUpdate));
  const [runIdFromParams] = useState(props.params[RouteParams.runId]);
  const buildInfo = useContext(BuildInfoContext);
  // Memoized: the toolbar effect below must not rerun on every render.
  const runRetry = useMemo(() => getCapability(buildInfo, Capabilities.RUN_RETRY), [buildInfo]);
  useEffect(() => {
    updateToolBarActions(
      buttons,
      runIdFromParams,
      run,
      runIsTerminal,
      runRetry,
      updateToolbar,
      () => forceUpdate,
      (_selectedIds, success) => {
        if (success) {
          // The polling owner first discovers a fresh run snapshot, then advances the task query's
          // reconciliation generation. This prevents a concurrent stale task read from winning.
          onRetryStarted?.();
        }
      },
    );
  }, [buttons, runIdFromParams, run, runIsTerminal, runRetry, updateToolbar, onRetryStarted]);

  return (
    <>
      {props.runRefreshError && (
        <Banner
          message='Unable to refresh this run. The last known run state is still shown. Refresh the page to try again.'
          additionalInfo={props.runRefreshError.message}
          mode='warning'
        />
      )}
      {graphNavigationError && (
        <Banner
          message='Unable to open the requested pipeline graph. The run page remains available.'
          additionalInfo={graphNavigationError}
          mode='warning'
        />
      )}
      <div className={classes(commonCss.page, padding(20, 't'))}>
        <MD2Tabs selectedTab={activeTab} tabs={TAB_NAMES} onSwitch={switchTab} />
        {/* DAG tab */}
        {activeTab === 0 && (
          <div
            className={commonCss.page}
            style={{
              position: 'relative',
              overflow: 'hidden',
            }}
          >
            <DagCanvas
              graphId={`run:${runId}`}
              layers={layers}
              elements={dynamicFlowElements}
              getSubDagElements={selectedNodeState?.navigationError ? undefined : getSubDagElements}
              selectedElement={activeSelection}
              focusNodeId={linkedTaskId ? activeSelectedNode?.id : undefined}
              onElementClick={onElementSelection}
            ></DagCanvas>

            {/* Side panel for Execution, Artifact, Sub-DAG. */}
            <div className='z-20'>
              <SidePanel
                isOpen={!!activeSelectedNode}
                title={getNodeName(activeSelectedNode)}
                onClose={closeNodeDetails}
                defaultWidth={'50%'}
              >
                <RuntimeNodeDetailsV2
                  layers={activeLayers}
                  pipelineJobString={pipelineJobStr}
                  runId={runId}
                  element={activeSelectedNode}
                  elementRuntimeInfo={selectedNodeRuntimeInfo}
                  namespace={namespace}
                  sourceFinished={runIsTerminal}
                ></RuntimeNodeDetailsV2>
              </SidePanel>
            </div>
          </div>
        )}

        {/* Run details tab */}
        {activeTab === 2 && (
          <div className={padding()}>
            <DetailsTable title='Run details' fields={getDetailsFields(run)} />

            {!!run.runtime_config?.parameters && (
              <DetailsTable
                title='Run parameters'
                fields={Object.entries(run.runtime_config?.parameters).map((param) => [
                  param[0],
                  param[1],
                ])}
              />
            )}
          </div>
        )}

        {activeTab === 1 && (
          <Suspense fallback={<div className={padding()}>Loading component tasks…</div>}>
            <RunTimeline
              run={run}
              tasks={tasks || []}
              loading={!isSuccess && !isError}
              error={isError ? error : undefined}
              onOpenTask={(taskId) => {
                const search = new URLSearchParams(location.search);
                search.delete('tab');
                search.set(QUERY_PARAMS.taskId, taskId);
                setSelectedTab(0);
                navigate({ pathname: location.pathname, search: search.toString() });
              }}
            />
          </Suspense>
        )}

        {/* Pipeline Spec tab */}
        {activeTab === 3 && (
          <div className={commonCss.codeEditor} data-testid={'spec-ir'}>
            <PipelineSpecTabContent templateString={pipelineJobStr || ''} />
          </div>
        )}
      </div>
    </>
  );
}

function buildLinkedTaskElement(task: V2PipelineTask): PipelineFlowElement {
  const isSubDag =
    task.type === PipelineTaskTaskType.DAG || task.type === PipelineTaskTaskType.LOOP;
  return {
    data: { label: getTaskDisplayName(task) },
    id: getTaskNodeKey(task.name || task.task_id || 'task'),
    position: { x: 0, y: 0 },
    type: isSubDag ? NodeTypeNames.SUB_DAG : NodeTypeNames.EXECUTION,
  };
}

async function getExperiment(experimentId: string | null): Promise<V2Experiment> {
  if (experimentId) {
    return Apis.experimentServiceApiV2.getExperiment(experimentId);
  }
  return Promise.resolve({});
}

function updateToolBar(
  run: V2Run | undefined,
  experiment: V2Experiment | undefined,
  updateToolBarCallback: (toolbarProps: Partial<ToolbarProps>) => void,
) {
  const runMetadata = run;
  if (runMetadata) {
    const pageTitle = (
      <div className={commonCss.flex}>
        {statusToIcon(runMetadata.state, runMetadata.created_at)}
        <span style={{ marginLeft: 10 }}>{runMetadata.display_name || 'Run name unknown'}</span>
      </div>
    );

    updateToolBarCallback({ pageTitle, pageTitleTooltip: runMetadata.display_name });
  }

  const breadcrumbs: Array<{ displayName: string; href: string }> = [];
  if (experiment && experiment.experiment_id && experiment.display_name) {
    breadcrumbs.push(
      { displayName: 'Experiments', href: RoutePage.EXPERIMENTS },
      {
        displayName: experiment.display_name,
        href: RoutePage.EXPERIMENT_DETAILS.replace(
          ':' + RouteParams.experimentId,
          experiment.experiment_id,
        ),
      },
    );
  } else {
    breadcrumbs.push({ displayName: 'All runs', href: RoutePage.RUNS });
  }
  updateToolBarCallback({ breadcrumbs });
}

function updateToolBarActions(
  buttons: Buttons,
  runIdFromParams: string,
  run: V2Run | undefined,
  runFinished: boolean,
  runRetry: Capability,
  updateToolbar: (toolbarProps: Partial<ToolbarProps>) => void,
  refresh: () => void,
  retry: (selectedIds: string[], success: boolean) => void,
) {
  const runMetadata = run;
  const getRunIdList = () =>
    runMetadata && runMetadata.run_id
      ? [runMetadata.run_id]
      : runIdFromParams
        ? [runIdFromParams]
        : [];

  buttons
    .retryRun(getRunIdList, true, retry)
    .cloneRun(getRunIdList, true)
    .terminateRun(getRunIdList, true, () => refresh());
  !runMetadata || runMetadata.storage_state === V2RunStorageState.ARCHIVED
    ? buttons.restore('run', getRunIdList, true, () => refresh())
    : buttons.archive('run', getRunIdList, true, () => refresh());

  const actions = buttons.getToolbarActionMap();
  actions[ButtonKeys.TERMINATE_RUN].disabled =
    (runMetadata && runMetadata.state === V2RuntimeState.CANCELING) || runFinished;
  actions[ButtonKeys.RETRY].disabled = !runMetadata || runMetadata.state !== V2RuntimeState.FAILED;
  if (!runRetry.supported) {
    actions[ButtonKeys.RETRY].disabled = true;
    actions[ButtonKeys.RETRY].disabledTitle =
      'Retrying a run is not available on this deployment.' +
      (runRetry.reason ? ` ${runRetry.reason}` : '');
  }

  updateToolbar({ actions });
}

function getActualStartTime(run?: V2Run): Date | undefined {
  if (run?.state_history) {
    for (let i = run.state_history.length - 1; i >= 0; i--) {
      const entry = run.state_history[i];
      if (entry.state === V2RuntimeState.RUNNING && entry.update_time !== undefined) {
        return entry.update_time;
      }
    }
  }
  return run?.scheduled_at;
}

function getDetailsFields(run?: V2Run): Array<KeyValue<string>> {
  const actualStart = getActualStartTime(run);
  const scheduledAt = run?.scheduled_at;
  const startDiffers =
    actualStart && scheduledAt && actualStart.getTime() !== scheduledAt.getTime();

  const fields: Array<KeyValue<string>> = [
    ['Run ID', run?.run_id || '-'],
    ['Workflow name', run?.display_name || '-'],
    ['Status', run?.state ? statusProtoMap.get(run?.state) : '-'],
    ['Description', run?.description || ''],
    ['Created at', run?.created_at ? formatDateString(run.created_at) : '-'],
    ['Started at', formatDateString(actualStart)],
    ['Finished at', hasFinishedV2(run?.state) ? formatDateString(run?.finished_at) : '-'],
    ['Duration', hasFinishedV2(run?.state) ? getRunDurationV2(run) : '-'],
  ];

  if (startDiffers) {
    const startedAtIndex = fields.findIndex((field) => field[0] === 'Started at');
    const scheduledAtField: KeyValue<string> = ['Scheduled at', formatDateString(scheduledAt)];
    if (startedAtIndex >= 0) {
      fields.splice(startedAtIndex, 0, scheduledAtField);
    } else {
      fields.push(scheduledAtField);
    }
  }

  return fields;
}
