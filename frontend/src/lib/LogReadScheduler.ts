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
import { RateLimitError } from './Apis';

// React Query shares identical requests. Bound the remaining distinct reads per
// client, including the executor, driver and artifact branches of each query.
const schedulers = new WeakMap<QueryClient, LogReadScheduler>();

export function logReads(client: QueryClient): LogReadScheduler {
  let scheduler = schedulers.get(client);
  if (!scheduler) {
    scheduler = new LogReadScheduler();
    schedulers.set(client, scheduler);
  }
  return scheduler;
}

class LogReadScheduler {
  private active = 0;
  private readonly waiting = new Set<() => void>();
  // Pod API throttling applies across the client. Artifact services can only
  // defer reads in their own namespace (empty for standalone deployments).
  private sharedArtifactResumeAt = 0;
  private readonly resumeAt = new Map<string | undefined, number>();

  private async acquire(signal: AbortSignal) {
    signal.throwIfAborted();
    if (this.active < 4) {
      this.active++;
      return;
    }
    if (this.waiting.size >= 16) throw new Error('Too many pending log reads. Retry later.');
    await new Promise<void>((resolve, reject) => {
      const admit = () => {
        signal.removeEventListener('abort', cancel);
        resolve();
      };
      const cancel = () => {
        this.waiting.delete(admit);
        reject(signal.reason);
      };
      this.waiting.add(admit);
      signal.addEventListener('abort', cancel, { once: true });
    });
  }

  async run<T>(
    parent: AbortSignal,
    read: (signal: AbortSignal, checkCooldown: (artifactNamespace?: string) => void) => Promise<T>,
    terminal = false,
  ): Promise<T> {
    const deadline = new AbortController();
    parent.throwIfAborted();
    const cancel = () => deadline.abort(parent.reason);
    parent.addEventListener('abort', cancel, { once: true });
    const signal = deadline.signal;
    const timer = setTimeout(
      () => deadline.abort(new Error('Log read timed out. Retry later.')),
      terminal ? 120_000 : 30_000,
    );
    let scope: string | undefined;
    const checkCooldown = (artifactNamespace?: string) => {
      scope = artifactNamespace;
      const now = Date.now();
      if (
        (scope !== undefined && now < this.sharedArtifactResumeAt) ||
        now < (this.resumeAt.get(undefined) ?? 0) ||
        now < (this.resumeAt.get(scope) ?? 0)
      ) {
        throw new Error('Log service busy. Retry later.');
      }
    };
    let acquired = false;
    try {
      await this.acquire(signal);
      acquired = true;
      signal.throwIfAborted();
      checkCooldown();
      return await read(signal, checkCooldown);
    } catch (error) {
      if (error instanceof RateLimitError) {
        const now = Date.now();
        for (const [key, until] of this.resumeAt) {
          if (until <= now) this.resumeAt.delete(key);
        }
        if (scope !== undefined && error.sharedArtifacts) {
          this.sharedArtifactResumeAt = Math.max(this.sharedArtifactResumeAt, error.retryAt);
        }
        this.resumeAt.set(
          scope,
          Math.max(this.resumeAt.get(scope) ?? 0, error.retryAt + 250 + Math.random() * 1000),
        );
      }
      throw error;
    } finally {
      parent.removeEventListener('abort', cancel);
      clearTimeout(timer);
      if (acquired) {
        // Transfer the slot directly so a newly arriving read cannot jump the queue.
        const next = this.waiting.values().next().value;
        if (next) {
          this.waiting.delete(next);
          next();
        } else {
          this.active--;
        }
      }
    }
  }
}
