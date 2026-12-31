/*
 * Copyright 2021 The Kubeflow Authors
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

import { Button } from '@mui/material';
import { onlineManager, useMutation, useQuery } from '@tanstack/react-query';
import { useContext, useMemo, useState } from 'react';
import {
  InputOutputsIOArtifact,
  PipelineTaskTaskPod,
  PipelineTaskTaskPodType,
  PipelineTaskTaskState,
  V2PipelineTask,
} from 'src/apisv2/run';
import MD2Tabs from 'src/atoms/MD2Tabs';
import { buildRuntimeArtifactRows, RuntimeArtifactValue } from 'src/components/RuntimeArtifactRows';
import Banner from 'src/components/Banner';
import DetailsTable from 'src/components/DetailsTable';
import LogViewer from 'src/components/LogViewer';
import { RuntimeInputOutputTab } from 'src/components/tabs/RuntimeInputOutputTab';
import { RuntimeMetricsVisualizations } from 'src/components/viewers/RuntimeMetricsVisualizations';
import { commonCss, padding } from 'src/Css';
import {
  KubernetesExecutorConfig,
  PvcMount,
} from 'src/generated/platform_spec/kubernetes_platform';
import { PlatformDeploymentConfig } from 'src/generated/pipeline_spec/pipeline_spec';
import { queryKeys } from 'src/hooks/queryKeys';
import { useLiveTaskLog } from 'src/hooks/useLiveTaskLog';
import { BuildInfoContext, Capabilities } from 'src/lib/BuildInfo';
import { logReads } from 'src/lib/LogReadScheduler';
import {
  Apis,
  LogAccessDeniedError,
  LogSourceUnavailableError,
  RateLimitError,
} from 'src/lib/Apis';
import { KeyValue } from 'src/lib/DetailsTableTypes';
import { errorToMessage, formatDateString } from 'src/lib/Utils';
import { readArtifactFile } from 'src/lib/v2/ArtifactFileUtils';
import { getComponentSpec } from 'src/lib/v2/NodeUtils';
import { getDebugPauseBarrier, requestDebugPauseResume } from 'src/lib/v2/DebugPauseUtils';
import {
  EXECUTOR_LOGS_ARTIFACT_KEY,
  flattenArtifactGroups,
  getArtifactDisplayName,
  getArtifactTypeName,
  getOutputArtifactByName,
  isTaskFinished,
} from 'src/lib/v2/RuntimeArtifactUtils';
import { NodeRuntimeInfo } from 'src/lib/v2/DynamicFlow';
import {
  getTaskDisplayName,
  getTaskLifecycleCategory,
  getTaskLifecycleMessage,
} from 'src/lib/v2/RunTaskUtils';
import { getTaskKeyFromNodeKey, NodeTypeNames } from 'src/lib/v2/StaticFlow';
import type { PipelineFlowElement } from 'src/lib/v2/FlowTypes';
import { convertYamlToPlatformSpec, convertYamlToV2PipelineSpec } from 'src/lib/v2/WorkflowUtils';

export const LOGS_DETAILS = 'logs_details';
const LOGS_FORBIDDEN = 'logs_forbidden';
export const LOGS_BANNER_MESSAGE = 'logs_banner_message';
export const LOGS_BANNER_ADDITIONAL_INFO = 'logs_banner_additional_info';
export const K8S_PLATFORM_KEY = 'kubernetes';
export const LIFECYCLE_WARNING_MESSAGE =
  "Kubernetes reported a problem with this task's pod. The task has not failed yet and may recover. Select Details to see the raw message.";
export const LIFECYCLE_ENDED_MESSAGE =
  "Kubernetes reported a problem with this task's pod before the run ended. Select Details to see the raw message.";
export const LIFECYCLE_FAILURE_MESSAGE =
  'The task failed after Kubernetes reported a problem with its pod. Select Details to see the raw message.';
// An unclassified message is a raw pod status, not a known problem, so it is worded as
// information and shown in blue, the same as on the graph node.
export const LIFECYCLE_STATUS_MESSAGE =
  'Kubernetes reported a pod status for this task that could not be classified. This is not necessarily a problem. Select Details to see the raw message.';
export const LIFECYCLE_STATUS_ENDED_MESSAGE =
  'Kubernetes reported a pod status for this task that could not be classified before the run ended. Select Details to see the raw message.';

function LifecycleBanner({
  task,
  sourceFinished,
}: {
  task?: V2PipelineTask;
  sourceFinished?: boolean;
}) {
  const lifecycleMessage = getTaskLifecycleMessage(task);
  if (!lifecycleMessage) {
    return null;
  }
  const failed = task?.state === PipelineTaskTaskState.FAILED;
  const unclassified = !failed && getTaskLifecycleCategory(task) === 'unknown';
  const message = failed
    ? LIFECYCLE_FAILURE_MESSAGE
    : unclassified
      ? sourceFinished
        ? LIFECYCLE_STATUS_ENDED_MESSAGE
        : LIFECYCLE_STATUS_MESSAGE
      : sourceFinished
        ? LIFECYCLE_ENDED_MESSAGE
        : LIFECYCLE_WARNING_MESSAGE;
  return (
    <Banner
      mode={failed ? 'error' : unclassified ? 'info' : 'warning'}
      message={message}
      additionalInfo={lifecycleMessage}
    />
  );
}

const SYSTEM_LOGS_UNAVAILABLE: ReadonlyMap<string, string> = new Map([
  [LOGS_BANNER_MESSAGE, 'System logs are not available yet.'],
]);

const NODE_INFO_UNKNOWN = (
  <div className='relative flex flex-col h-screen'>
    <div className='absolute top-1/2 left-1/2 transform -translate-x-1/2 -translate-y-1/2'>
      Unable to retrieve node info.
    </div>
  </div>
);

const NODE_STATE_UNAVAILABLE = (
  <div className='relative flex flex-col h-screen'>
    <div className='absolute top-1/2 left-1/2 transform -translate-x-1/2 -translate-y-1/2'>
      Content is not available yet.
    </div>
  </div>
);

interface RuntimeNodeDetailsV2Props {
  layers: string[];
  pipelineJobString?: string;
  runId?: string;
  element?: PipelineFlowElement | null;
  elementRuntimeInfo?: NodeRuntimeInfo | null;
  namespace?: string;
  sourceFinished?: boolean;
}

export function RuntimeNodeDetailsV2({
  layers,
  pipelineJobString,
  runId,
  element,
  elementRuntimeInfo,
  namespace,
  sourceFinished,
}: RuntimeNodeDetailsV2Props) {
  if (!element) {
    return NODE_INFO_UNKNOWN;
  }
  if (element.type === NodeTypeNames.EXECUTION) {
    return (
      <TaskNodeDetail
        pipelineJobString={pipelineJobString}
        runId={runId}
        element={element}
        task={elementRuntimeInfo?.task}
        layers={layers}
        namespace={namespace}
        sourceFinished={sourceFinished}
      />
    );
  }
  if (element.type === NodeTypeNames.ARTIFACT) {
    return (
      <ArtifactNodeDetail
        task={elementRuntimeInfo?.task}
        artifactGroup={elementRuntimeInfo?.artifactGroup}
        namespace={namespace}
        sourceFinished={sourceFinished}
      />
    );
  }
  if (element.type === NodeTypeNames.SUB_DAG) {
    return (
      <SubDAGNodeDetail
        element={element}
        task={elementRuntimeInfo?.task}
        namespace={namespace}
        sourceFinished={sourceFinished}
      />
    );
  }
  return NODE_INFO_UNKNOWN;
}

interface TaskNodeDetailProps {
  pipelineJobString?: string;
  runId?: string;
  element?: PipelineFlowElement | null;
  task?: V2PipelineTask;
  layers: string[];
  namespace?: string;
  sourceFinished?: boolean;
}

function getLatestTaskPod(
  task: V2PipelineTask | undefined,
  type: PipelineTaskTaskPodType,
): PipelineTaskTaskPod | undefined {
  const pods = task?.pods || [];
  for (let index = pods.length - 1; index >= 0; index--) {
    if (pods[index].type === type) {
      return pods[index];
    }
  }
  return undefined;
}

// A state change starts a new query. React Query drops placeholderData on error,
// so retain the last complete read for this source while the panel is mounted.
function useLastLogRead(source: string, data: Map<string, string> | undefined) {
  const [last, setLast] = useState<{ source: string; data?: Map<string, string> }>({ source });
  const denied = data?.has(LOGS_FORBIDDEN);
  const complete = data?.has(LOGS_DETAILS) ? data : undefined;
  if (source !== last.source || (denied && last.data) || (complete && complete !== last.data)) {
    setLast({ source, data: complete });
  }
  return complete ?? (!denied && source === last.source ? last.data : undefined);
}

function TaskNodeDetail({
  pipelineJobString,
  runId,
  element,
  task,
  layers,
  namespace,
  sourceFinished,
}: TaskNodeDetailProps) {
  const [selectedTab, setSelectedTab] = useState(0);
  const executorPod = getLatestTaskPod(task, PipelineTaskTaskPodType.EXECUTOR);
  const driverPod = getLatestTaskPod(task, PipelineTaskTaskPodType.DRIVER);
  const executorLogsArtifact = task
    ? getOutputArtifactByName(task, EXECUTOR_LOGS_ARTIFACT_KEY)
    : undefined;
  const logsSourceIdentity = JSON.stringify([
    executorPod?.name,
    driverPod?.name,
    executorLogsArtifact?.artifact_id,
    executorLogsArtifact?.uri,
  ]);
  // Resume on the next staggered tick instead of refreshing all viewers on reconnect.
  const [interval] = useState(() => 10_000 + Math.floor(Math.random() * 2000));
  const live = !!task && !sourceFinished && !isTaskFinished(task.state);
  // Without pods, a running task's log comes from the API server. Unlike other capabilities, it must
  // be reported: older servers cannot do this.
  const buildInfo = useContext(BuildInfoContext);
  const streamed =
    live && !executorPod && !!buildInfo?.capabilities?.[Capabilities.LIVE_TASK_LOGS]?.supported;
  const liveLog = useLiveTaskLog(streamed && selectedTab === 2, runId, task?.task_id);
  const polling = {
    retry: false,
    // Paused queries resume immediately on reconnect even with refetchOnReconnect off.
    // Keep live reads on their own ticks and skip transport while offline.
    networkMode: live ? ('always' as const) : ('online' as const),
    refetchOnReconnect: !live,
    refetchOnWindowFocus: false,
    refetchInterval: live ? interval : (false as const),
  };
  const {
    data: logsInfo,
    isPlaceholderData,
    error: logsQueryError,
    refetch: refetchLogs,
  } = useQuery<Map<string, string>, Error>({
    queryKey: queryKeys.taskLogs(
      runId,
      task?.task_id,
      task?.state,
      namespace,
      logsSourceIdentity,
      sourceFinished,
    ),
    queryFn: ({ client, signal }) => {
      if (!task) {
        throw new Error('No task is found.');
      }
      if (task.state === PipelineTaskTaskState.CACHED) return getLogsInfo(task);
      if (!onlineManager.isOnline()) throw new Error('Offline. Reconnect to load logs.');
      return logReads(client).run(
        signal,
        (active, checkCooldown) => getLogsInfo(task, runId, namespace, active, checkCooldown),
        !live,
      );
    },
    enabled: !!task && selectedTab === 2 && !streamed,
    subscribed: selectedTab === 2,
    // Pod/artifact identity changes identify a new attempt or a newly available log source. Keep
    // the last readable output visible while that source is fetched instead of blanking the tab.
    placeholderData: (previousLogs, previousQuery) => {
      const previous = previousQuery?.queryKey[1] as
        { taskId?: string; runId?: string; namespace?: string } | undefined;
      return task?.task_id &&
        previous?.taskId === task.task_id &&
        previous.runId === runId &&
        previous.namespace === namespace
        ? previousLogs
        : undefined;
    },
    // Live logs and transient "not available yet" responses must recover while the task runs.
    ...polling,
    networkMode: task?.state === PipelineTaskTaskState.CACHED ? 'always' : polling.networkMode,
  });

  const driverLogUri = getDriverLogUri(task);
  const {
    data: driverLogsInfo,
    error: driverError,
    refetch: refetchDriverLogs,
  } = useQuery({
    queryKey: queryKeys.driverLogs(
      runId,
      task?.task_id,
      task?.state,
      namespace,
      driverLogUri,
      sourceFinished,
    ),
    queryFn: ({ client, signal }) => {
      if (!driverLogUri) {
        throw new Error('No driver log URI is found.');
      }
      if (!onlineManager.isOnline()) throw new Error('Offline. Reconnect to load logs.');
      return logReads(client).run(
        signal,
        (active, checkCooldown) => {
          checkCooldown(namespace || '');
          return getDriverLogsInfo(driverLogUri, namespace, active);
        },
        !live,
      );
    },
    enabled: !!task && !!driverLogUri && selectedTab === 3,
    subscribed: selectedTab === 3,
    ...polling,
  });

  const scope = [runId, task?.task_id, namespace];
  const lastLogs = useLastLogRead(
    JSON.stringify([...scope, logsSourceIdentity]),
    isPlaceholderData ? undefined : logsInfo,
  );
  const lastDriverLogs = useLastLogRead(JSON.stringify([...scope, driverLogUri]), driverLogsInfo);
  // What was streamed stays until the finished task's saved log is loaded.
  const logsDetails =
    (streamed ? undefined : (logsInfo?.get(LOGS_DETAILS) ?? lastLogs?.get(LOGS_DETAILS))) ??
    liveLog.text;
  const logsQueryFailed = !!logsQueryError || !!logsInfo?.has(LOGS_BANNER_ADDITIONAL_INFO);
  const retainedNotice = lastLogs?.get(LOGS_BANNER_MESSAGE);
  let logsBannerMessage = logsInfo?.get(LOGS_BANNER_MESSAGE) ?? retainedNotice;
  if (logsQueryFailed && logsDetails) {
    logsBannerMessage = `Could not refresh logs. ${retainedNotice ?? 'Showing the last successful read.'}`;
  } else if (logsQueryError) {
    logsBannerMessage = 'Failed to retrieve pod logs.';
  }
  const logsBannerAdditionalInfo =
    logsQueryError?.message || logsInfo?.get(LOGS_BANNER_ADDITIONAL_INFO);
  const systemLogsInfo = driverLogUri
    ? (lastDriverLogs ?? driverLogsInfo)
    : SYSTEM_LOGS_UNAVAILABLE;
  const driverFailure = driverError?.message || driverLogsInfo?.get(LOGS_BANNER_ADDITIONAL_INFO);

  return (
    <div className={commonCss.page}>
      <LifecycleBanner task={task} sourceFinished={sourceFinished} />
      {runId && !sourceFinished && (
        <DebugPauseResumeBanner
          // Remount on run/task/barrier identity so a previous task's
          // successful Resume doesn't leave this button disabled.
          key={`${runId}:${task?.task_id ?? 'none'}:${getDebugPauseBarrier(task) ?? 'none'}`}
          runId={runId}
          task={task}
        />
      )}
      <MD2Tabs
        tabs={['Input/Output', 'Task Details', 'Logs', 'System Logs']}
        selectedTab={selectedTab}
        onSwitch={setSelectedTab}
      />
      <div className={commonCss.page}>
        {selectedTab === 0 &&
          (task ? (
            <RuntimeInputOutputTab task={task} namespace={namespace} />
          ) : (
            NODE_STATE_UNAVAILABLE
          ))}
        {selectedTab === 1 && (
          <div className={padding(20)}>
            <RuntimeTaskDetails element={element} task={task} />
            <TaskPodsDetails pods={task?.pods} />
            <TaskVolumeMountsDetails
              element={element}
              layers={layers}
              pipelineJobString={pipelineJobString}
            />
          </div>
        )}
        {selectedTab === 2 && streamed && (
          <LogsTabPanel
            details={logsDetails}
            bannerMessage={
              liveLog.error
                ? 'Could not follow the log. Trying again.'
                : logsDetails
                  ? undefined
                  : 'Waiting for the task to write to its log.'
            }
            bannerAdditionalInfo={liveLog.error}
            bannerMode={liveLog.error ? 'error' : 'info'}
          />
        )}
        {selectedTab === 2 && !streamed && (
          <LogsTabPanel
            details={logsDetails || undefined}
            bannerMessage={logsBannerMessage}
            bannerAdditionalInfo={logsBannerAdditionalInfo}
            bannerMode={logsDetails && !logsQueryFailed ? 'info' : 'error'}
            onRefresh={
              logsDetails && !logsQueryFailed
                ? undefined
                : () => void refetchLogs({ cancelRefetch: false })
            }
          />
        )}
        {selectedTab === 3 && (
          <LogsTabPanel
            details={systemLogsInfo?.get(LOGS_DETAILS)}
            bannerMessage={
              driverFailure
                ? systemLogsInfo?.get(LOGS_DETAILS)
                  ? 'Could not refresh system logs. Showing the last successful read.'
                  : 'Failed to retrieve system logs.'
                : systemLogsInfo?.get(LOGS_BANNER_MESSAGE)
            }
            bannerAdditionalInfo={driverFailure}
            bannerMode={driverLogUri ? 'error' : 'info'}
            onRefresh={
              driverLogUri ? () => void refetchDriverLogs({ cancelRefetch: false }) : undefined
            }
          />
        )}
      </div>
    </div>
  );
}

export function getTaskDetailsFields(
  element?: PipelineFlowElement | null,
  task?: V2PipelineTask,
): Array<KeyValue<string>> {
  if (!element) {
    return [];
  }
  const details: Array<KeyValue<string>> = [['Task ID', task?.task_id || element.id || '-']];
  if (!task) {
    return details;
  }
  details.push(['Task name', getTaskDisplayName(task, '-')]);
  details.push(['Task type', task.type || '-']);
  details.push(['Status', formatTaskState(task.state)]);
  details.push(['Created At', formatDateString(task.create_time)]);
  details.push(['Finished At', isTaskFinished(task.state) ? formatDateString(task.end_time) : '-']);
  if (task.parent_task_id) {
    details.push(['Parent task ID', task.parent_task_id]);
  }
  if (task.scope_path) {
    details.push(['Scope path', task.scope_path]);
  }
  if (task.cache_fingerprint) {
    details.push(['Cache fingerprint', task.cache_fingerprint]);
  }
  if (task.type_attributes && Object.keys(task.type_attributes).length) {
    details.push(['Type attributes', JSON.stringify(task.type_attributes)]);
  }
  // Successful retries can retain the failed attempt's status metadata. Errors remain
  // available alongside their original state and timestamp in state history.
  if (
    task.status_metadata?.message &&
    task.state !== PipelineTaskTaskState.SUCCEEDED &&
    task.state !== PipelineTaskTaskState.CACHED
  ) {
    details.push(['Message', task.status_metadata.message]);
  }
  const stateHistory = (task.state_history || [])
    .map((status) => {
      const value = `${formatTaskState(status.state)} · ${formatDateString(status.update_time)}`;
      return status.error?.message ? `${value} · ${status.error.message}` : value;
    })
    .join('\n');
  if (stateHistory) {
    details.push(['State history', stateHistory]);
  }
  return details;
}

interface DebugPauseResumeBannerProps {
  runId: string;
  task?: V2PipelineTask;
}

// Banner shown while a task is parked at a debug-pause barrier. Resume
// writes the flag via UpdateTask (see DebugPauseUtils.ts); the launcher
// observes it on its next poll.
function DebugPauseResumeBanner({ runId, task }: DebugPauseResumeBannerProps) {
  const barrier = getDebugPauseBarrier(task);
  const resumeMutation = useMutation({
    mutationFn: () => {
      if (!task) {
        throw new Error('No task is available to resume.');
      }
      return requestDebugPauseResume(runId, task);
    },
  });

  if (!barrier) {
    return null;
  }

  const barrierDescription =
    barrier === 'before'
      ? 'before running'
      : barrier === 'on_error'
        ? 'after failing'
        : 'after running';

  return (
    <div className={padding(20, 'lrt')}>
      <Banner
        mode='warning'
        message={`This task is paused ${barrierDescription} for debugging.`}
        additionalInfo={
          resumeMutation.isError
            ? `Failed to request resume: ${
                resumeMutation.error instanceof Error
                  ? resumeMutation.error.message
                  : String(resumeMutation.error)
              }`
            : resumeMutation.isSuccess
              ? 'Resume requested. The task will continue shortly.'
              : undefined
        }
      />
      <Button
        variant='contained'
        color='primary'
        disabled={resumeMutation.isPending || resumeMutation.isSuccess}
        onClick={() => resumeMutation.mutate()}
      >
        {resumeMutation.isPending ? 'Resuming...' : 'Resume'}
      </Button>
    </div>
  );
}

function TaskPodsDetails({ pods = [] }: { pods?: PipelineTaskTaskPod[] }) {
  if (!pods.length) return null;
  // The API preserves pod order but exposes no attempt number. Keep that order
  // without inferring retry numbers from potentially missing driver/executor pods.
  return (
    <details>
      <summary className={commonCss.header2}>Pods ({pods.length})</summary>
      {pods.map((pod, index) => (
        <DetailsTable
          key={pod.uid || `${pod.type}-${pod.name}-${index}`}
          title={`Pod ${index + 1} · ${pod.type || 'Unknown'}`}
          fields={[
            ['Name', pod.name || '-'],
            ['UID', pod.uid || '-'],
          ]}
        />
      ))}
    </details>
  );
}

function RuntimeTaskDetails({
  element,
  task,
}: {
  element?: PipelineFlowElement | null;
  task?: V2PipelineTask;
}) {
  return (
    <>
      <DetailsTable
        title='Task Details'
        fields={getTaskDetailsFields(element, task).filter(([name]) => name !== 'State history')}
      />
      {!!task?.state_history?.length && (
        <table style={{ width: '100%', borderCollapse: 'collapse', marginTop: 16 }}>
          <caption className={commonCss.header2} style={{ textAlign: 'left' }}>
            State history
          </caption>
          <thead>
            <tr>
              <th style={{ textAlign: 'left', padding: 8 }}>State</th>
              <th style={{ textAlign: 'left', padding: 8 }}>Updated at</th>
            </tr>
          </thead>
          <tbody>
            {task.state_history.map((status, index) => (
              <tr key={index}>
                <td style={{ verticalAlign: 'top', padding: 8 }}>
                  {formatTaskState(status.state)}
                  {status.error?.message && (
                    <div style={{ overflowWrap: 'anywhere' }}>{status.error.message}</div>
                  )}
                </td>
                <td
                  style={{ verticalAlign: 'top', padding: 8, fontVariantNumeric: 'tabular-nums' }}
                >
                  {formatDateString(status.update_time)}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </>
  );
}

function formatTaskState(state?: PipelineTaskTaskState): string {
  if (!state || state === PipelineTaskTaskState.RUNTIME_STATE_UNSPECIFIED) {
    return 'Unknown';
  }
  return state.charAt(0) + state.slice(1).toLowerCase();
}

function getNodeVolumeMounts(
  layers: string[],
  pipelineJobString?: string,
  element?: PipelineFlowElement | null,
): Array<KeyValue<string>> {
  if (!pipelineJobString || !element) {
    return [];
  }
  const taskKey = getTaskKeyFromNodeKey(element.id);
  const pipelineSpec = convertYamlToV2PipelineSpec(pipelineJobString);
  const componentSpec = getComponentSpec(pipelineSpec, layers, taskKey);
  const platformSpec = convertYamlToPlatformSpec(pipelineJobString);
  if (!platformSpec || !platformSpec.platforms[K8S_PLATFORM_KEY]) {
    return [];
  }
  const deploymentSpec = PlatformDeploymentConfig.fromJSON(
    platformSpec.platforms[K8S_PLATFORM_KEY].deploymentSpec,
  );
  const matchedExecutor = Object.entries(deploymentSpec.executors).find(
    ([executorName]) => executorName === componentSpec?.executorLabel,
  );
  if (!matchedExecutor) {
    return [];
  }
  const executor = KubernetesExecutorConfig.fromJSON(matchedExecutor[1]);
  return Object.values(executor.pvcMount)
    .map((mount) => PvcMount.fromJSON(mount))
    .map((mount) => [mount.mountPath, mount.taskOutputParameter?.producerTask]);
}

interface TaskVolumeMountsDetailsProps {
  element?: PipelineFlowElement | null;
  layers: string[];
  pipelineJobString?: string;
}

function TaskVolumeMountsDetails({
  element,
  layers,
  pipelineJobString,
}: TaskVolumeMountsDetailsProps) {
  const fields = useMemo(
    () => getNodeVolumeMounts(layers, pipelineJobString, element),
    [element, layers, pipelineJobString],
  );
  return <DetailsTable title='Volume Mounts' fields={fields} />;
}

interface LogsTabPanelProps {
  details?: string;
  bannerMessage?: string;
  bannerAdditionalInfo?: string;
  bannerMode: 'info' | 'error';
  onRefresh?: () => void;
}

function LogsTabPanel({
  details,
  bannerMessage,
  bannerAdditionalInfo,
  bannerMode,
  onRefresh,
}: LogsTabPanelProps) {
  return (
    <div className={commonCss.page}>
      {bannerMessage && (
        <Banner
          message={bannerMessage}
          additionalInfo={bannerAdditionalInfo}
          mode={bannerMode}
          refresh={onRefresh}
        />
      )}
      {details !== undefined && (
        <div className={commonCss.pageOverflowHidden} data-testid='logs-view-window'>
          <LogViewer logLines={details.split(/[\r\n]+/)} />
        </div>
      )}
    </div>
  );
}

/** Location of the driver (system) log artifact recorded by the centralized driver, if any. */
export function getDriverLogUri(task?: V2PipelineTask): string | undefined {
  const driverLogUri = task?.status_metadata?.custom_properties?.driver_logs_uri;
  return typeof driverLogUri === 'string' && driverLogUri ? driverLogUri : undefined;
}

function handleLogReadError(error: unknown, logsInfo: Map<string, string>, signal?: AbortSignal) {
  if (error instanceof RateLimitError) throw error;
  // A 401 or 403 invalidates retained logs even if the deadline interrupted the response body.
  if (error instanceof LogAccessDeniedError) {
    logsInfo.set(LOGS_FORBIDDEN, 'true');
    return;
  }
  signal?.throwIfAborted();
}

// Uses the same keys as getLogsInfo so both log tabs render through LogsTabPanel.
export async function getDriverLogsInfo(
  driverLogUri: string,
  namespace?: string,
  signal?: AbortSignal,
): Promise<Map<string, string>> {
  const logsInfo = new Map<string, string>();
  try {
    logsInfo.set(LOGS_DETAILS, await readArtifactFile({ uri: driverLogUri }, namespace, signal));
  } catch (error) {
    handleLogReadError(error, logsInfo, signal);
    logsInfo.set(LOGS_BANNER_MESSAGE, 'Failed to retrieve system logs.');
    logsInfo.set(LOGS_BANNER_ADDITIONAL_INFO, `Error response: ${await errorToMessage(error)}`);
  }
  return logsInfo;
}

export async function getLogsInfo(
  task: V2PipelineTask,
  runId?: string,
  namespace?: string,
  signal?: AbortSignal,
  checkCooldown?: (artifactNamespace?: string) => void,
): Promise<Map<string, string>> {
  const logsInfo = new Map<string, string>();
  if (task.state === PipelineTaskTaskState.CACHED) {
    logsInfo.set(LOGS_DETAILS, 'This step output is taken from cache.');
    return logsInfo;
  }

  const executorPod = getLatestTaskPod(task, PipelineTaskTaskPodType.EXECUTOR);
  const driverPod = getLatestTaskPod(task, PipelineTaskTaskPodType.DRIVER);
  const taskCreatedAt = task.create_time;
  const createdAt =
    taskCreatedAt && !Number.isNaN(taskCreatedAt.getTime())
      ? taskCreatedAt.toISOString().split('T')[0]
      : new Date().toISOString().split('T')[0];
  let podLogsError: unknown;
  if (runId && executorPod?.name) {
    try {
      logsInfo.set(
        LOGS_DETAILS,
        await Apis.getPodLogs(runId, executorPod.name, namespace || '', createdAt, signal),
      );
      return logsInfo;
    } catch (error) {
      handleLogReadError(error, logsInfo, signal);
      if (!(error instanceof LogSourceUnavailableError)) {
        logsInfo.set(LOGS_BANNER_MESSAGE, 'Failed to retrieve pod logs.');
        logsInfo.set(LOGS_BANNER_ADDITIONAL_INFO, `Error response: ${await errorToMessage(error)}`);
        return logsInfo;
      }
      podLogsError = error;
    }
  } else {
    podLogsError = new Error('Task pod information is not available.');
  }

  signal?.throwIfAborted();
  // Another task may have received a 429 while the executor request was in flight.
  const executorLogsArtifact = getOutputArtifactByName(task, EXECUTOR_LOGS_ARTIFACT_KEY);
  let artifactLogsError: unknown;
  let driverLogsError: unknown;
  if (executorLogsArtifact?.uri) {
    checkCooldown?.(namespace || executorLogsArtifact.namespace || '');
    try {
      logsInfo.set(LOGS_DETAILS, await readArtifactFile(executorLogsArtifact, namespace, signal));
      return logsInfo;
    } catch (error) {
      handleLogReadError(error, logsInfo, signal);
      artifactLogsError = error;
    }
  } else if (runId && driverPod?.name) {
    checkCooldown?.();
    try {
      logsInfo.set(
        LOGS_DETAILS,
        await Apis.getPodLogs(runId, driverPod.name, namespace || '', createdAt, signal),
      );
      logsInfo.set(
        LOGS_BANNER_MESSAGE,
        'Showing driver initialization logs. These are not component executor output logs.',
      );
      return logsInfo;
    } catch (error) {
      handleLogReadError(error, logsInfo, signal);
      driverLogsError = error;
    }
  }

  const podErrorMessage = await errorToMessage(podLogsError);
  logsInfo.set(
    LOGS_BANNER_MESSAGE,
    artifactLogsError
      ? 'Task logs could not be loaded from the saved artifact.'
      : driverLogsError
        ? 'Failed to retrieve task logs.'
        : 'Failed to retrieve pod logs.',
  );
  const additionalInfo = [`Pod logs error: ${podErrorMessage}`];
  if (artifactLogsError) {
    additionalInfo.push(`Executor logs artifact error: ${await errorToMessage(artifactLogsError)}`);
  }
  if (driverLogsError) {
    additionalInfo.push(`Driver pod logs error: ${await errorToMessage(driverLogsError)}`);
  }
  logsInfo.set(
    LOGS_BANNER_ADDITIONAL_INFO,
    artifactLogsError || driverLogsError
      ? additionalInfo.join('\n')
      : `Error response: ${podErrorMessage}`,
  );
  return logsInfo;
}

interface ArtifactNodeDetailProps {
  task?: V2PipelineTask;
  artifactGroup?: InputOutputsIOArtifact;
  namespace?: string;
  sourceFinished?: boolean;
}

function ArtifactNodeDetail({
  task,
  artifactGroup,
  namespace,
  sourceFinished,
}: ArtifactNodeDetailProps) {
  const [selectedTab, setSelectedTab] = useState(0);
  const [hasOpenedVisualization, setHasOpenedVisualization] = useState(false);
  const artifacts = artifactGroup?.artifacts || [];
  if (!task || !artifactGroup || !artifacts.length) {
    return NODE_STATE_UNAVAILABLE;
  }
  return (
    <div className={commonCss.page}>
      <MD2Tabs
        tabs={['Artifact Info', 'Visualization']}
        selectedTab={selectedTab}
        onSwitch={(tab) => {
          setSelectedTab(tab);
          if (tab === 1) {
            setHasOpenedVisualization(true);
          }
        }}
      />
      <div className={padding(20)}>
        <div hidden={selectedTab !== 0}>
          <ArtifactInfo task={task} artifactGroup={artifactGroup} namespace={namespace} />
        </div>
        {(selectedTab === 1 || hasOpenedVisualization) && (
          <div hidden={selectedTab !== 1}>
            <RuntimeMetricsVisualizations
              artifacts={artifacts}
              active={selectedTab === 1}
              artifactKey={artifactGroup.artifact_key}
              namespace={namespace}
              sourceFinished={sourceFinished || isTaskFinished(task.state)}
            />
          </div>
        )}
      </div>
    </div>
  );
}

function ArtifactInfo({
  task,
  artifactGroup,
  namespace,
}: Required<Pick<ArtifactNodeDetailProps, 'task' | 'artifactGroup'>> &
  Pick<ArtifactNodeDetailProps, 'namespace'>) {
  const artifactEntries = flattenArtifactGroups([artifactGroup]);
  const uriRows = buildRuntimeArtifactRows([artifactGroup]);
  const firstArtifact = artifactEntries[0].artifact;
  const artifactInfo: Array<KeyValue<string>> = [
    ['Upstream Task Name', getTaskDisplayName(task, '-')],
    ['Artifact Name', getArtifactDisplayName(firstArtifact, artifactGroup.artifact_key)],
    ['Artifact Type', getArtifactTypeName(firstArtifact)],
    ['Created At', formatDateString(firstArtifact.created_at)],
  ];
  if (artifactEntries.length > 1) {
    artifactInfo.push(['Artifact Count', String(artifactEntries.length)]);
  }
  return (
    <div>
      <h3>{getArtifactDisplayName(firstArtifact, artifactGroup.artifact_key)}</h3>
      <DetailsTable title='Artifact Info' fields={artifactInfo} />
      <DetailsTable
        title='Artifact Value'
        fields={uriRows}
        valueComponent={RuntimeArtifactValue}
        valueComponentProps={{ namespace }}
      />
    </div>
  );
}

interface SubDAGNodeDetailProps {
  element: PipelineFlowElement;
  task?: V2PipelineTask;
  namespace?: string;
  sourceFinished?: boolean;
}

function SubDAGNodeDetail({ element, task, namespace, sourceFinished }: SubDAGNodeDetailProps) {
  const [selectedTab, setSelectedTab] = useState(0);
  return (
    <div className={commonCss.page}>
      <LifecycleBanner task={task} sourceFinished={sourceFinished} />
      <MD2Tabs
        tabs={['Input/Output', 'Task Details']}
        selectedTab={selectedTab}
        onSwitch={setSelectedTab}
      />
      <div className={commonCss.page}>
        {selectedTab === 0 &&
          (task ? (
            <RuntimeInputOutputTab task={task} namespace={namespace} />
          ) : (
            NODE_STATE_UNAVAILABLE
          ))}
        {selectedTab === 1 && (
          <div className={padding(20)}>
            <RuntimeTaskDetails element={element} task={task} />
            <TaskPodsDetails pods={task?.pods} />
          </div>
        )}
      </div>
    </div>
  );
}
