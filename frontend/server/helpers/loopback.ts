// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
import { Handler } from 'express';
import { isIP } from 'net';

/** Reports whether a host name or IP literal can only refer to this machine. */
export function isLoopbackHost(host: string | undefined): boolean {
  if (!host) {
    return false;
  }
  const name = host.toLowerCase().replace(/\.$/, '');
  if (name === 'localhost' || name === '::1') {
    return true;
  }
  return isIP(name) === 4 && name.startsWith('127.');
}

/** Returns the host of a Host header, without its port or IPv6 brackets. */
function hostOf(authority: string | undefined): string | undefined {
  if (!authority) {
    return undefined;
  }
  if (authority.startsWith('[')) {
    return authority.slice(1, authority.indexOf(']'));
  }
  return authority.split(':')[0];
}

/** Reports whether an Origin header names this server, comparing it to the Host header. */
function isOwnOrigin(origin: string, authority: string | undefined): boolean {
  if (!authority) {
    return false;
  }
  const own = authority.toLowerCase();
  // "null", which a sandboxed page sends, is neither.
  return [`http://${own}`, `https://${own}`].includes(origin.toLowerCase());
}

/**
 * Rejects requests with a non-loopback Host (DNS rebinding), and browser requests from any origin
 * but this server's own.
 *
 * Other applications on this machine are refused too. Requests without an Origin are allowed.
 */
export const loopbackHostOnly: Handler = (req, res, next) => {
  if (!isLoopbackHost(hostOf(req.headers.host))) {
    res
      .status(403)
      .type('text/plain')
      .send('This server only answers requests addressed to localhost.');
    return;
  }
  const origin = req.headers.origin;
  if (typeof origin === 'string' && !isOwnOrigin(origin, req.headers.host)) {
    res
      .status(403)
      .type('text/plain')
      .send('This server only answers requests made from pages it serves itself.');
    return;
  }
  next();
};
