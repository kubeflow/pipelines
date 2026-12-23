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

import { QueryClient } from '@tanstack/react-query';
import { PipelineTaskTaskState, V2PipelineTask } from 'src/apisv2/run';
import {
  captureTerminalTaskReconciliation,
  evaluateTerminalTaskReconciliation,
  getRunTasksRefetchInterval,
  isTerminalTaskReconciliationComplete,
  RUN_TASKS_REFETCH_INTERVAL,
  runTasksQueryKey,
  TerminalTaskReconciliation,
} from 'src/lib/v2/RunTaskQueryPolicy';

describe('RunTaskQueryPolicy', () => {
  it('uses a separate cache key for each retry generation', () => {
    expect(runTasksQueryKey('run-1', 0)).toEqual(['run_tasks', { id: 'run-1' }]);
    expect(runTasksQueryKey('run-1', 2)).toEqual([
      'run_tasks',
      { id: 'run-1', retryRefreshVersion: 2 },
    ]);
  });

  it('starts from zero when nothing is cached', () => {
    expect(captureTerminalTaskReconciliation(new QueryClient(), 'run-1', 0)).toEqual({
      dataUpdateBaseline: 0,
      errorUpdateBaseline: 0,
      retryRefreshVersion: 0,
      runId: 'run-1',
    });
  });

  it('stops after three failed attempts', () => {
    const baseline = captureTerminalTaskReconciliation(new QueryClient(), 'run-1', 0);
    const evaluate = (errorUpdateCount: number) =>
      evaluateTerminalTaskReconciliation(
        { dataUpdateCount: 0, error: new Error('boom'), errorUpdateCount },
        baseline,
        'run-1',
        0,
        undefined,
      );

    expect(isTerminalTaskReconciliationComplete(evaluate(2))).toBe(false);
    expect(isTerminalTaskReconciliationComplete(evaluate(3))).toBe(true);
  });
});

describe('getRunTasksRefetchInterval', () => {
  const task = (state: PipelineTaskTaskState): V2PipelineTask => ({
    run_id: 'run-1',
    state,
    task_id: `task-${state}`,
  });
  const finished = [task(PipelineTaskTaskState.SUCCEEDED)];
  const unfinished = [task(PipelineTaskTaskState.RUNNING)];
  const baseline: TerminalTaskReconciliation = {
    dataUpdateBaseline: 0,
    errorUpdateBaseline: 0,
    retryRefreshVersion: 0,
    runId: 'run-1',
  };
  const interval = (
    queryState: { data?: V2PipelineTask[]; dataUpdateCount: number; errorUpdateCount?: number },
    options: {
      isTerminal?: boolean;
      reconciliation?: TerminalTaskReconciliation | null;
      retryRefreshVersion?: number;
      preRetryTasks?: V2PipelineTask[];
    } = {},
  ) =>
    getRunTasksRefetchInterval(
      { error: null, errorUpdateCount: 0, ...queryState },
      options.isTerminal ?? true,
      options.reconciliation === undefined ? baseline : options.reconciliation,
      'run-1',
      options.retryRefreshVersion ?? 0,
      options.preRetryTasks,
    );

  it('polls while the run is active', () => {
    expect(interval({ data: unfinished, dataUpdateCount: 5 }, { isTerminal: false })).toBe(
      RUN_TASKS_REFETCH_INTERVAL,
    );
  });

  it('does not poll a terminal run that has no baseline', () => {
    expect(interval({ data: finished, dataUpdateCount: 1 }, { reconciliation: null })).toBe(false);
  });

  it('keeps polling a terminal run until one attempt has completed', () => {
    expect(interval({ data: finished, dataUpdateCount: 0 })).toBe(RUN_TASKS_REFETCH_INTERVAL);
  });

  it('stops after one accepted snapshot with every task finished', () => {
    expect(interval({ data: finished, dataUpdateCount: 1 })).toBe(false);
  });

  it('keeps polling while a task is unfinished, then gives up after three attempts', () => {
    expect(interval({ data: unfinished, dataUpdateCount: 2 })).toBe(RUN_TASKS_REFETCH_INTERVAL);
    expect(interval({ data: unfinished, dataUpdateCount: 3 })).toBe(false);
  });

  it('keeps polling after a retry while the snapshot still equals the pre-retry tasks', () => {
    const retry = { ...baseline, retryRefreshVersion: 1 };
    const options = { reconciliation: retry, retryRefreshVersion: 1, preRetryTasks: finished };

    expect(interval({ data: [...finished], dataUpdateCount: 1 }, options)).toBe(
      RUN_TASKS_REFETCH_INTERVAL,
    );
    expect(
      interval({ data: [task(PipelineTaskTaskState.FAILED)], dataUpdateCount: 1 }, options),
    ).toBe(false);
  });
});
