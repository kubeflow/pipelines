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
import { apiErrorToMessage } from 'src/lib/ApiErrors';

describe('apiErrorToMessage', () => {
  it('reads the API server message from a response error', async () => {
    const error = new ResponseError(
      new Response(JSON.stringify({ error: 'too many', message: 'at most 20 namespaces' }), {
        status: 400,
      }),
    );
    expect(await apiErrorToMessage(error)).toBe('at most 20 namespaces');
  });

  it('falls back to the body text, the status and plain errors', async () => {
    expect(
      await apiErrorToMessage(new ResponseError(new Response('plain text', { status: 500 }))),
    ).toBe('plain text');
    expect(await apiErrorToMessage(new ResponseError(new Response('', { status: 403 })))).toBe(
      'Request failed with HTTP 403.',
    );
    expect(await apiErrorToMessage(new Error('network down'))).toBe('network down');
  });
});
