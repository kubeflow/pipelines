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

import { Request } from 'express';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AuthorizeResourcesEnum, AuthorizeVerbEnum } from '../src/generated/apisv2/auth/index.js';
import { getAuthorizeFn } from './auth.js';

describe('getAuthorizeFn', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('reads incoming identity header case-insensitively for mixed-case config', async () => {
    const mockedFetch = vi
      .fn()
      .mockResolvedValue(
        new Response('{}', { status: 200, headers: { 'Content-Type': 'application/json' } }),
      );
    vi.stubGlobal('fetch', mockedFetch);

    const authorize = getAuthorizeFn(
      {
        enabled: true,
        kubeflowUserIdHeader: 'Kubeflow-UserId',
        kubeflowUserIdPrefix: '',
      },
      { apiServerAddress: 'http://ml-pipeline:8888' },
    );

    const err = await authorize(
      {
        resources: AuthorizeResourcesEnum.VIEWERS,
        verb: AuthorizeVerbEnum.GET,
        namespace: 'ns-a',
      },
      { headers: { 'kubeflow-userid': 'alice@example.com' } } as unknown as Request,
    );

    expect(err).toBeUndefined();
    expect(mockedFetch).toHaveBeenCalledTimes(1);
    const [, init] = mockedFetch.mock.calls[0];
    expect(new Headers(init?.headers).get('kubeflow-userid')).toBe('alice@example.com');
  });

  it('preserves the existing lowercase default header name', async () => {
    const mockedFetch = vi
      .fn()
      .mockResolvedValue(
        new Response('{}', { status: 200, headers: { 'Content-Type': 'application/json' } }),
      );
    vi.stubGlobal('fetch', mockedFetch);

    const authorize = getAuthorizeFn(
      {
        enabled: true,
        kubeflowUserIdHeader: 'x-goog-authenticated-user-email',
        kubeflowUserIdPrefix: '',
      },
      { apiServerAddress: 'http://ml-pipeline:8888' },
    );

    const err = await authorize(
      {
        resources: AuthorizeResourcesEnum.VIEWERS,
        verb: AuthorizeVerbEnum.GET,
        namespace: 'ns-a',
      },
      {
        headers: { 'x-goog-authenticated-user-email': 'accounts.google.com:user@example.com' },
      } as unknown as Request,
    );

    expect(err).toBeUndefined();
    expect(mockedFetch).toHaveBeenCalledTimes(1);
    const [, init] = mockedFetch.mock.calls[0];
    expect(new Headers(init?.headers).get('x-goog-authenticated-user-email')).toBe(
      'accounts.google.com:user@example.com',
    );
  });

  it('uses the first value when the identity header is an array', async () => {
    const mockedFetch = vi
      .fn()
      .mockResolvedValue(
        new Response('{}', { status: 200, headers: { 'Content-Type': 'application/json' } }),
      );
    vi.stubGlobal('fetch', mockedFetch);

    const authorize = getAuthorizeFn(
      {
        enabled: true,
        kubeflowUserIdHeader: 'X-Auth-Request-Email',
        kubeflowUserIdPrefix: '',
      },
      { apiServerAddress: 'http://ml-pipeline:8888' },
    );

    const err = await authorize(
      {
        resources: AuthorizeResourcesEnum.VIEWERS,
        verb: AuthorizeVerbEnum.GET,
        namespace: 'ns-a',
      },
      {
        headers: { 'x-auth-request-email': ['first@example.com', 'second@example.com'] },
      } as unknown as Request,
    );

    expect(err).toBeUndefined();
    const [, init] = mockedFetch.mock.calls[0];
    expect(new Headers(init?.headers).get('x-auth-request-email')).toBe('first@example.com');
  });

  it('omits the identity header when absent from req.headers', async () => {
    const mockedFetch = vi
      .fn()
      .mockResolvedValue(
        new Response('{}', { status: 200, headers: { 'Content-Type': 'application/json' } }),
      );
    vi.stubGlobal('fetch', mockedFetch);

    const authorize = getAuthorizeFn(
      {
        enabled: true,
        kubeflowUserIdHeader: 'Kubeflow-UserId',
        kubeflowUserIdPrefix: '',
      },
      { apiServerAddress: 'http://ml-pipeline:8888' },
    );

    await authorize(
      {
        resources: AuthorizeResourcesEnum.VIEWERS,
        verb: AuthorizeVerbEnum.GET,
        namespace: 'ns-a',
      },
      { headers: {} } as unknown as Request,
    );

    const [, init] = mockedFetch.mock.calls[0];
    expect(new Headers(init?.headers).has('kubeflow-userid')).toBe(false);
    expect(new Headers(init?.headers).get('kubeflow-userid')).toBeNull();
  });

  it('skips authorization request when auth is disabled', async () => {
    const mockedFetch = vi.fn();
    vi.stubGlobal('fetch', mockedFetch);

    const authorize = getAuthorizeFn(
      {
        enabled: false,
        kubeflowUserIdHeader: 'Kubeflow-UserId',
        kubeflowUserIdPrefix: '',
      },
      { apiServerAddress: 'http://ml-pipeline:8888' },
    );

    const err = await authorize(
      {
        resources: AuthorizeResourcesEnum.VIEWERS,
        verb: AuthorizeVerbEnum.GET,
        namespace: 'ns-a',
      },
      { headers: {} } as unknown as Request,
    );

    expect(err).toBeUndefined();
    expect(mockedFetch).not.toHaveBeenCalled();
  });
});
