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

/**
 * Reports whether an Origin header names the server that a request is addressed to:
 * the same host and port as its Host header, over http or https.
 */
function isOwnOrigin(origin: string, authority: string | undefined): boolean {
  if (!authority) {
    return false;
  }
  const own = authority.toLowerCase();
  // "null", which a sandboxed page sends, is neither.
  return [`http://${own}`, `https://${own}`].includes(origin.toLowerCase());
}

/**
 * Rejects requests that are not addressed to this machine by a loopback name, and requests
 * that a page from another site makes.
 *
 * A server that listens on a loopback address is still reachable from a web page on
 * another site whose domain is made to resolve to 127.0.0.1 (DNS rebinding). Such a
 * request carries that site's name in its Host header, which this refuses.
 *
 * Any other page can also simply address http://127.0.0.1 from the browser of someone
 * who runs this server. The browser then names the page's origin in the Origin header,
 * which is refused unless it is this server's own. A loopback name is not enough: a
 * notebook server or a development server on another port is on this machine too, and
 * so is a page of theirs that somebody got a script into. Requests without an Origin,
 * as a navigation or a command-line client sends them, are not affected.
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
