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

import { expect, it, vi } from 'vitest';

const render = vi.hoisted(() => vi.fn(() => getComputedStyle(document.documentElement).fontSize));
vi.mock('react-dom/client', () => ({ createRoot: () => ({ render }) }));
vi.mock('./Viewer', () => ({ Viewer: () => null }));

it('applies root font sizing before the standalone graph can mount', async () => {
  const root = document.createElement('div');
  root.id = 'root';
  const data = document.createElement('script');
  data.id = 'kfp-data';
  data.type = 'application/json';
  data.textContent = '{}';
  document.body.append(root, data);
  try {
    await import('./index');
    expect(render).toHaveReturnedWith('13px');
  } finally {
    root.remove();
    data.remove();
  }
});
