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
import { Request, RequestHandler } from 'express';
import { TLSSocket } from 'tls';

export interface CsrfOptions {
  publicOrigin?: string;
  trustProxyProto?: boolean;
}

function parseHttpUrl(value: string): URL {
  if (!/^https?:\/\//.test(value) || /[\s\\]/.test(value)) throw new Error('Invalid URL');
  const url = new URL(value);
  if (
    !['http:', 'https:'].includes(url.protocol) ||
    url.username ||
    url.password ||
    url.hostname.includes('*') ||
    url.hostname.includes(',')
  ) {
    throw new Error('Invalid HTTP origin');
  }
  return url;
}

/** Validate configuration at startup, never accept a wildcard or URL path. */
export function normalizePublicOrigin(value: string | undefined): string | undefined {
  if (value === undefined) return undefined;
  try {
    const url = parseHttpUrl(value);
    if (!/^https?:\/\/[^/?#]+\/?$/.test(value) || url.pathname !== '/' || url.search || url.hash) {
      throw new Error('Not an origin');
    }
    return url.origin;
  } catch {
    throw new Error(
      'UI_PUBLIC_ORIGIN must be an exact HTTP(S) origin without a path, query, or fragment',
    );
  }
}

function singleHeader(req: Request, name: string): string | undefined {
  let count = 0;
  for (let i = 0; i < req.rawHeaders.length; i += 2) {
    if (req.rawHeaders[i].toLowerCase() === name) count++;
  }
  const value = req.headers[name];
  if (count > 1 || Array.isArray(value)) throw new Error('Duplicate provenance header');
  return value;
}

/** Reject browser-origin mutations without reading or changing request bodies. */
export function createCsrfGuard(options: CsrfOptions = {}): RequestHandler {
  const configuredOrigin = normalizePublicOrigin(options.publicOrigin);
  return (req, res, next) => {
    if (['GET', 'HEAD', 'OPTIONS'].includes(req.method)) return next();
    try {
      const origin = singleHeader(req, 'origin');
      const referer = singleHeader(req, 'referer');
      const site = singleHeader(req, 'sec-fetch-site');
      // SDK cookie and bearer clients have no browser provenance headers.
      if (origin === undefined && referer === undefined && site === undefined) return next();
      if (site !== undefined && site !== 'same-origin' && site !== 'none') {
        throw new Error('Cross-origin browser request');
      }
      let expected = configuredOrigin;
      if (!expected) {
        let protocol = req.socket instanceof TLSSocket && req.socket.encrypted ? 'https' : 'http';
        const source = origin ?? referer;
        if (site === 'same-origin' && source !== undefined) {
          // The browser already compared schemes, and pages cannot set this header.
          // Take its scheme because TLS may end at a proxy. Still compare Host below.
          protocol = parseHttpUrl(source).protocol.slice(0, -1);
        } else if (options.trustProxyProto) {
          const forwardedProtocol = singleHeader(req, 'x-forwarded-proto');
          if (forwardedProtocol !== undefined) {
            if (forwardedProtocol !== 'http' && forwardedProtocol !== 'https') {
              throw new Error('Invalid forwarded protocol');
            }
            protocol = forwardedProtocol;
          }
        }
        // Host is preserved by the supported gateway. Never trust forwarded host.
        const host = singleHeader(req, 'host');
        if (!host || /[\s/?#@\\,]/.test(host)) throw new Error('Invalid host');
        const target = parseHttpUrl(`${protocol}://${host}`);
        expected = target.origin;
      }
      if (origin !== undefined) {
        const source = parseHttpUrl(origin);
        if (
          !/^https?:\/\/[^/?#]+$/.test(origin) ||
          source.pathname !== '/' ||
          source.search ||
          source.hash
        ) {
          throw new Error('Invalid Origin');
        }
        if (source.origin !== expected) throw new Error('Origin mismatch');
      } else if (referer !== undefined && parseHttpUrl(referer).origin !== expected) {
        throw new Error('Referer mismatch');
      }
      return next();
    } catch {
      res.setHeader('Cache-Control', 'no-store');
      res
        .status(403)
        .send(
          'Cross-origin requests that change state are not allowed. Use the same-origin UI or a non-browser API client.',
        );
    }
  };
}
