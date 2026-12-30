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

import { expect, it } from 'vitest';
import viteConfig from '../vite.config.mts';

it('preserves the browser host for uploads to the loopback-only frontend server', () => {
  const { server } = viteConfig({ command: 'serve', mode: 'development' });
  // Vite matches /api before /apis. Check every prefix that can handle uploads.
  const upload = '/apis/v2/pipelines/upload';
  const routes = Object.entries(server.proxy).filter(([prefix]) => upload.startsWith(prefix));
  expect(routes.length).toBeGreaterThan(0);
  for (const [prefix, options] of routes) {
    expect(options.changeOrigin, prefix).toBe(false);
  }
});
