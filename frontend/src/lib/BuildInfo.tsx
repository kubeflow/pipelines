/**
 * Copyright 2023 The Kubeflow Authors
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

import React from 'react';
import { Apis, BuildInfo, Capability } from '../lib/Apis';
import { logger } from './Utils';

interface BuildInfoProviderState {
  buildInfo: BuildInfo | undefined;
}

export const BuildInfoContext = React.createContext<BuildInfo | undefined>(undefined);

/** Names of the capabilities an API server may report. */
export const Capabilities = {
  RECURRING_RUNS: 'recurring_runs',
  RUN_RETRY: 'run_retry',
  LIVE_TASK_LOGS: 'live_task_logs',
} as const;

/**
 * Returns whether a feature is supported. Unreported features count as supported, for older servers
 * or while build info loads.
 */
export function getCapability(buildInfo: BuildInfo | undefined, name: string): Capability {
  return buildInfo?.capabilities?.[name] ?? { supported: true };
}
export class BuildInfoProvider extends React.Component<
  React.PropsWithChildren,
  BuildInfoProviderState
> {
  state = {
    buildInfo: undefined,
  };
  async componentDidMount() {
    try {
      const buildInfo = await Apis.getBuildInfo();
      this.setState({ buildInfo });
    } catch (err) {
      logger.error('Failed to retrieve build info', err);
    }
  }
  render() {
    return <BuildInfoContext.Provider value={this.state.buildInfo} {...this.props} />;
  }
}
