/*
 * Copyright 2026 The Kubeflow Authors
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

import { Capabilities, getCapability } from './BuildInfo';

describe('getCapability', () => {
  it('treats a feature as supported until the API server says otherwise', () => {
    // Build info has not loaded yet.
    expect(getCapability(undefined, Capabilities.RECURRING_RUNS)).toEqual({ supported: true });
    // An API server that predates capability reporting.
    expect(getCapability({ apiServerReady: true }, Capabilities.RECURRING_RUNS)).toEqual({
      supported: true,
    });
    // A capability this server does not know.
    expect(
      getCapability(
        { capabilities: { recurring_runs: { supported: false } } },
        Capabilities.RUN_RETRY,
      ),
    ).toEqual({ supported: true });
  });

  it('returns what the API server reports', () => {
    const reported = {
      supported: false,
      reason: 'The scheduled-workflow controller is not enabled.',
    };
    expect(
      getCapability({ capabilities: { recurring_runs: reported } }, Capabilities.RECURRING_RUNS),
    ).toEqual(reported);
  });
});
