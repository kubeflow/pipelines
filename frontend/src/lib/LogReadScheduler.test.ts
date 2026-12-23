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
import { RateLimitError } from './Apis';
import { logReads } from './LogReadScheduler';

describe('Run Details log scheduling', () => {
  afterEach(() => vi.useRealTimers());

  it('bounds active work and the waiting queue and drops abandoned reads', async () => {
    const client = new QueryClient();
    const blocker = Promise.withResolvers<string>();
    const active = vi.fn(() => blocker.promise);
    const queued = vi.fn(async () => 'queued');
    const signal = new AbortController().signal;
    const reads = Array.from({ length: 4 }, () => logReads(client).run(signal, active));
    const cancel = new AbortController();
    const pending = logReads(client).run(cancel.signal, queued);
    const backlog = Array.from({ length: 15 }, () => logReads(client).run(signal, queued));
    await expect(logReads(client).run(signal, queued)).rejects.toThrow('Too many pending');
    expect(active).toHaveBeenCalledTimes(4);
    expect(queued).not.toHaveBeenCalled();
    cancel.abort();
    await expect(pending).rejects.toMatchObject({ name: 'AbortError' });
    blocker.resolve('done');
    await Promise.all([...reads, ...backlog]);
    expect(queued).toHaveBeenCalledTimes(15);
  });

  it('releases a stalled request when the deadline expires', async () => {
    vi.useFakeTimers();
    const scheduler = logReads(new QueryClient());
    const check = expect(
      scheduler.run(
        new AbortController().signal,
        (signal) =>
          new Promise((_, reject) => {
            signal.addEventListener('abort', () => reject(signal.reason));
          }),
      ),
    ).rejects.toThrow('timed out');
    await vi.advanceTimersByTimeAsync(30_000);
    await check;
  });

  it('caps shared artifact delays and keeps pod reads independent', async () => {
    vi.useFakeTimers();
    const scheduler = logReads(new QueryClient());
    const signal = new AbortController().signal;
    await expect(
      scheduler.run(signal, async (_, check) => {
        check('ns');
        throw new RateLimitError('limited', '3600', true);
      }),
    ).rejects.toThrow('limited');
    const other = () => scheduler.run(signal, async (_, check) => check('other'));
    await expect(other()).rejects.toThrow('busy');
    await expect(scheduler.run(signal, async () => 'pod')).resolves.toBe('pod');
    await vi.advanceTimersByTimeAsync(300_000);
    await expect(other()).rejects.toThrow('busy');
    await vi.advanceTimersByTimeAsync(2_000);
    await expect(other()).resolves.toBeUndefined();
  });

  it('applies HTTP-date backoff to queued requests only in the same client', async () => {
    vi.useFakeTimers();
    const client = new QueryClient();
    const signal = new AbortController().signal;
    const error = new RateLimitError('busy', new Date(Date.now() + 20_000).toUTCString());
    await expect(
      logReads(client).run(signal, async () => {
        throw error;
      }),
    ).rejects.toBe(error);
    const read = vi.fn(async () => 'ok');
    await vi.advanceTimersByTimeAsync(19_000);
    await expect(logReads(client).run(signal, read)).rejects.toThrow('busy');
    expect(read).not.toHaveBeenCalled();
    await expect(logReads(new QueryClient()).run(signal, read)).resolves.toBe('ok');
    await vi.advanceTimersByTimeAsync(3000);
    await expect(logReads(client).run(signal, read)).resolves.toBe('ok');
  });
});
