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

import { ResponseError } from 'src/apisv2/pipeline';
import {
  getSharedFromNamespace,
  sharingErrorToMessage,
  validateSharedNamespaces,
} from 'src/components/PipelineSharing';

describe('getSharedFromNamespace', () => {
  it('returns the owner only for pipelines from another namespace', () => {
    expect(getSharedFromNamespace({ namespace: 'owner' }, 'consumer')).toBe('owner');
    expect(getSharedFromNamespace({ namespace: 'owner' }, 'owner')).toBeUndefined();
    expect(getSharedFromNamespace({ namespace: '' }, 'consumer')).toBeUndefined();
    expect(getSharedFromNamespace({ namespace: 'owner' }, undefined)).toBeUndefined();
    expect(getSharedFromNamespace(null, 'consumer')).toBeUndefined();
  });
});

describe('validateSharedNamespaces', () => {
  it('accepts valid consumer namespaces', () => {
    expect(validateSharedNamespaces(['team-a', 'b1'], 'owner')).toBeUndefined();
    expect(validateSharedNamespaces([], 'owner')).toBeUndefined();
  });

  it('rejects invalid names, the owner namespace and more than 20 entries', () => {
    expect(validateSharedNamespaces(['Team_A'], 'owner')).toMatch(/"Team_A" is not a valid/);
    expect(validateSharedNamespaces(['a'.repeat(64)], 'owner')).toMatch(/is not a valid/);
    expect(validateSharedNamespaces(['owner'], 'owner')).toMatch(/"owner" owns this pipeline/);
    const tooMany = Array.from({ length: 22 }, (_, index) => `ns-${index}`);
    expect(validateSharedNamespaces(tooMany, 'owner')).toMatch(/at most 20 namespaces; remove 2/);
  });
});

describe('sharingErrorToMessage', () => {
  it('reads the API server message from a response error', async () => {
    const error = new ResponseError(
      new Response(JSON.stringify({ error: 'too many', message: 'at most 20 namespaces' }), {
        status: 400,
      }),
    );
    expect(await sharingErrorToMessage(error)).toBe('at most 20 namespaces');
  });

  it('falls back to the body text, the status and plain errors', async () => {
    expect(
      await sharingErrorToMessage(new ResponseError(new Response('plain text', { status: 500 }))),
    ).toBe('plain text');
    expect(await sharingErrorToMessage(new ResponseError(new Response('', { status: 403 })))).toBe(
      'Request failed with HTTP 403.',
    );
    expect(await sharingErrorToMessage(new Error('network down'))).toBe('network down');
  });
});
