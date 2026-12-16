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
import {
  captureTerminalTaskReconciliation,
  evaluateTerminalTaskReconciliation,
  isTerminalTaskReconciliationComplete,
  runTasksQueryKey,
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
