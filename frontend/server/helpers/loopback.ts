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

/** Returns the host of an Origin header, or undefined when it names none. */
function originHost(origin: string): string | undefined {
  try {
    const host = new URL(origin).hostname;
    return host.startsWith('[') ? host.slice(1, -1) : host;
  } catch {
    // "null", which a sandboxed page sends, and anything else that is not a URL.
    return undefined;
  }
}

/**
 * Rejects requests that are not addressed to this machine by a loopback name, and requests
 * that a page from another site makes.
 *
 * A server that listens on a loopback address is still reachable from a web page on
 * another site whose domain is made to resolve to 127.0.0.1 (DNS rebinding). Such a
 * request carries that site's name in its Host header, which this refuses.
 *
 * A page on another site can also simply address http://127.0.0.1 from the browser of
 * someone who runs this server. The browser then names the page's site in the Origin
 * header, which is refused unless it is this machine too. Requests without an Origin, as
 * a navigation or a command-line client sends them, are not affected.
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
  if (typeof origin === 'string' && !isLoopbackHost(originHost(origin))) {
    res
      .status(403)
      .type('text/plain')
      .send('This server only answers requests made from pages it serves itself.');
    return;
  }
  next();
};
