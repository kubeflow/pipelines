/**
 * Copyright 2026 The Kubeflow Authors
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

import { useEffect, useState } from 'react';
import { Apis, LogSourceUnavailableError } from 'src/lib/Apis';
import { errorToMessage } from 'src/lib/Utils';

export const LIVE_LOG_RENDER_MS = 250;
export const LIVE_LOG_RECONNECT_MS = 2000;
export const LIVE_LOG_ERROR_RECONNECT_MS = 10_000;
/** Older output is dropped, so that a chatty task cannot exhaust the browser's memory. */
export const LIVE_LOG_MAX_CHARS = 5_000_000;
export const LIVE_LOG_TRUNCATED = '[Earlier output is not shown while the task runs.]\n';

export interface LiveTaskLog {
  text?: string;
  error?: string;
}

/**
 * Follows a running task's log while active, reconnecting when the stream ends: the task may be
 * retried, or not launched yet. The text is kept once inactive, until the task changes.
 */
export function useLiveTaskLog(active: boolean, runId?: string, taskId?: string): LiveTaskLog {
  const source = JSON.stringify([runId, taskId]);
  const [state, setState] = useState<LiveTaskLog & { source: string }>({ source });

  useEffect(() => {
    if (!active || !runId || !taskId) return undefined;
    const controller = new AbortController();
    const { signal } = controller;
    let renderTimer: ReturnType<typeof setTimeout> | undefined;
    let reconnectTimer: ReturnType<typeof setTimeout> | undefined;

    const follow = async () => {
      // Every connection sends the attempt's log from its start.
      let text = '';
      let truncated = false;
      const render = (ended: boolean) => {
        clearTimeout(renderTimer);
        renderTimer = undefined;
        if (signal.aborted || !text) return;
        const shown = truncated ? LIVE_LOG_TRUNCATED + text : text;
        setState((previous) =>
          // Do not flash back to the beginning while a reconnection catches up.
          !ended && previous.source === source && previous.text?.startsWith(shown)
            ? { source, text: previous.text }
            : { source, text: shown },
        );
      };
      let delay = LIVE_LOG_RECONNECT_MS;
      try {
        await Apis.followTaskLog(
          runId,
          taskId,
          (chunk) => {
            text += chunk;
            if (text.length > LIVE_LOG_MAX_CHARS) {
              // Cut well below the limit, so that this does not happen for every chunk.
              const cut = text.slice(-LIVE_LOG_MAX_CHARS / 2);
              text = cut.slice(cut.indexOf('\n') + 1);
              truncated = true;
            }
            renderTimer ??= setTimeout(() => render(false), LIVE_LOG_RENDER_MS);
          },
          signal,
        );
        render(true);
      } catch (error) {
        render(false);
        if (signal.aborted) return;
        if (!(error instanceof LogSourceUnavailableError)) {
          delay = LIVE_LOG_ERROR_RECONNECT_MS;
          const message = await errorToMessage(error);
          if (signal.aborted) return;
          setState((previous) => ({
            source,
            text: previous.source === source ? previous.text : undefined,
            error: message,
          }));
        }
      }
      if (!signal.aborted) reconnectTimer = setTimeout(() => void follow(), delay);
    };
    void follow();

    return () => {
      controller.abort();
      clearTimeout(renderTimer);
      clearTimeout(reconnectTimer);
    };
  }, [active, runId, taskId, source]);

  return state.source === source ? state : {};
}
