// Copyright 2026 The Kubeflow Authors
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

import type { QueryClient } from '@tanstack/react-query';
import { isEqual } from 'lodash';
import type { V2PipelineTask } from 'src/apisv2/run';
import { queryKeys } from 'src/hooks/queryKeys';
import { preserveDeepEqualData } from 'src/lib/v2/QueryUtils';
import { listAllRunTasks } from 'src/lib/v2/RunTaskUtils';
import { isTaskFinished } from 'src/lib/v2/RuntimeArtifactUtils';

export const RUN_TASKS_STALE_TIME = 10000;
export const RUN_TASKS_REFETCH_INTERVAL = 10000;
export const MAX_TERMINAL_TASK_RECONCILIATION_ATTEMPTS = 3;

export interface TerminalTaskReconciliation {
  dataUpdateBaseline: number;
  errorUpdateBaseline: number;
  retryRefreshVersion: number;
  runId: string;
}

export interface TaskReconciliationQueryState {
  data?: V2PipelineTask[];
  dataUpdateCount: number;
  error: unknown | null;
  errorUpdateCount: number;
}

export interface TerminalTaskEvaluation {
  completedAttemptCount: number;
  hasBaseline: boolean;
  needsReconciliation: boolean;
}

export function runTasksQueryKey(runId: string, retryRefreshVersion: number) {
  return queryKeys.runTasks(runId, retryRefreshVersion || undefined);
}

// Remembers how many results the cache had when the run became terminal.
export function captureTerminalTaskReconciliation(
  queryClient: QueryClient,
  runId: string,
  retryRefreshVersion: number,
): TerminalTaskReconciliation {
  const state = queryClient.getQueryState(runTasksQueryKey(runId, retryRefreshVersion));
  return {
    dataUpdateBaseline: state?.dataUpdateCount || 0,
    errorUpdateBaseline: state?.errorUpdateCount || 0,
    retryRefreshVersion,
    runId,
  };
}

export function evaluateTerminalTaskReconciliation(
  queryState: TaskReconciliationQueryState,
  reconciliation: TerminalTaskReconciliation | null,
  runId: string,
  retryRefreshVersion: number,
  preRetryTasks: V2PipelineTask[] | undefined,
): TerminalTaskEvaluation {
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

export function isTerminalTaskReconciliationComplete(evaluation: TerminalTaskEvaluation): boolean {
  return (
    evaluation.completedAttemptCount > 0 &&
    (evaluation.completedAttemptCount >= MAX_TERMINAL_TASK_RECONCILIATION_ATTEMPTS ||
      !evaluation.needsReconciliation)
  );
}

// The parts of the task query that do not depend on the run's state.
export function runTasksQueryOptions(runId: string, retryRefreshVersion: number) {
  return {
    queryKey: runTasksQueryKey(runId, retryRefreshVersion),
    queryFn: () => listAllRunTasks(runId),
    structuralSharing: preserveDeepEqualData,
    staleTime: RUN_TASKS_STALE_TIME,
  };
}

// How long to wait before the next task fetch, or false to stop polling.
export function getRunTasksRefetchInterval(
  queryState: TaskReconciliationQueryState,
  runIsTerminal: boolean,
  reconciliation: TerminalTaskReconciliation | null,
  runId: string,
  retryRefreshVersion: number,
  preRetryTasks: V2PipelineTask[] | undefined,
): number | false {
  if (!runIsTerminal) {
    return RUN_TASKS_REFETCH_INTERVAL;
  }
  const evaluation = evaluateTerminalTaskReconciliation(
    queryState,
    reconciliation,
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
    return RUN_TASKS_REFETCH_INTERVAL;
  }
  return isTerminalTaskReconciliationComplete(evaluation) ? false : RUN_TASKS_REFETCH_INTERVAL;
}
