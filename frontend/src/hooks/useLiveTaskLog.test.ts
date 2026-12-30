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

import { act, renderHook } from '@testing-library/react';
import { Apis } from 'src/lib/Apis';
import {
  LIVE_LOG_ERROR_RECONNECT_MS,
  LIVE_LOG_MAX_CHARS,
  LIVE_LOG_RECONNECT_MS,
  LIVE_LOG_RENDER_MS,
  LIVE_LOG_TRUNCATED,
  useLiveTaskLog,
} from './useLiveTaskLog';

describe('useLiveTaskLog', () => {
  interface Connection {
    write: (text: string) => void;
    end: () => void;
    fail: (error: Error) => void;
  }
  // Of the mounted hook; strict mode mounts it twice.
  let connections: Connection[];
  const advance = (ms: number) => act(async () => vi.advanceTimersByTimeAsync(ms));

  beforeEach(() => {
    vi.useFakeTimers();
    connections = [];
    vi.spyOn(Apis, 'followTaskLog').mockImplementation(
      (_run, _task, write, signal) =>
        new Promise<void>((end, fail) => {
          const connection = { write, end, fail };
          connections.push(connection);
          signal.addEventListener('abort', () => {
            connections = connections.filter((other) => other !== connection);
          });
        }),
    );
  });
  afterEach(() => vi.useRealTimers());

  it('replaces the text with that of a retry, without flashing back on a reconnection', async () => {
    const { result } = renderHook(() => useLiveTaskLog(true, 'run', 'task'));
    connections[0].write('one\ntwo\n');
    await advance(LIVE_LOG_RENDER_MS);
    expect(result.current.text).toBe('one\ntwo\n');

    connections[0].end();
    await advance(LIVE_LOG_RECONNECT_MS);
    connections[1].write('one\n');
    await advance(LIVE_LOG_RENDER_MS);
    expect(result.current).toMatchObject({ text: 'one\ntwo\n' });

    connections[1].write('two\nthree\n');
    connections[1].end();
    await advance(LIVE_LOG_RECONNECT_MS);
    expect(result.current.text).toBe('one\ntwo\nthree\n');
    connections[2].write('second attempt\n');
    await advance(LIVE_LOG_RENDER_MS);
    expect(result.current.text).toBe('second attempt\n');
  });

  it('keeps the text on an error, and recovers', async () => {
    const { result } = renderHook(() => useLiveTaskLog(true, 'run', 'task'));
    connections[0].write('one\n');
    connections[0].fail(new Error('connection reset'));
    await advance(0);
    expect(result.current).toMatchObject({ text: 'one\n', error: 'connection reset' });
    await advance(LIVE_LOG_ERROR_RECONNECT_MS);
    connections[1].write('one\n');
    await advance(LIVE_LOG_RENDER_MS);
    expect(result.current.text).toBe('one\n');
    expect(result.current.error).toBeUndefined();
  });

  it('keeps the end of a log that is too long, and nothing of another task', async () => {
    const { result, rerender } = renderHook(({ task }) => useLiveTaskLog(true, 'run', task), {
      initialProps: { task: 'task' },
    });
    connections[0].write('x'.repeat(LIVE_LOG_MAX_CHARS) + '\nlast\n');
    await advance(LIVE_LOG_RENDER_MS);
    expect(result.current.text).toBe(LIVE_LOG_TRUNCATED + 'last\n');
    rerender({ task: 'another' });
    expect(result.current.text).toBeUndefined();
  });
});
