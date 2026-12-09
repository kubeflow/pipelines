// Copyright 2026 The Kubeflow Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
// http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Test support: Octokit's hook pipeline and GitHub's ETag behavior, offline.
'use strict';

const crypto = require('node:crypto');

const WRITES = new Set(['createCommitStatus', 'addLabels', 'removeLabel']);
const etagOf = data => `W/"${crypto.createHash('sha256').update(JSON.stringify(data ?? null)).digest('hex')}"`;

// before-after-hook binds every wrapper to the caller's options object. A
// wrapper that passes different options to `request` is ignored by inner hooks.
function pipeline() {
  const registry = [];
  return {
    hook: {
      wrap: (name, hook) => { if (name === 'request') registry.push(hook); },
      remove: (name, hook) => {
        const index = registry.indexOf(hook);
        if (index >= 0) registry.splice(index, 1);
      },
    },
    registered: () => registry.length,
    send: (options, transport) => registry.reduce(
      (next, hook) => hook.bind(null, next, options), () => transport(options))(),
  };
}

// Answer like api.github.com: a matching validator gets an uncharged 304.
// `read` always runs, so a fake API still observes every request.
async function answer(options, read, counts) {
  const result = await read();
  if (options.method !== 'GET') {
    counts.charged++;
    return result;
  }
  const etag = etagOf(result.data);
  const validator = options.headers?.['if-none-match'];
  if (validator !== undefined) counts.conditional++;
  if (validator === etag) {
    counts.notModified++;
    throw Object.assign(Error('Not modified'), {status: 304,
      response: {status: 304, headers: {etag, 'x-ratelimit-used': String(counts.charged), 'content-length': '0'}}});
  }
  counts.charged++;
  return {status: 200, url: options.url, ...result,
    headers: {...result.headers, etag, 'x-ratelimit-used': String(counts.charged)}};
}

// Route a method-level fake client through the pipeline without changing what
// its methods return. Paginated reads count as one request per call.
function install(github) {
  const counts = {charged: 0, notModified: 0, conditional: 0};
  const {hook, send} = pipeline();
  const original = new Map();
  const names = new Map();
  for (const [namespace, methods] of Object.entries(github.rest)) {
    for (const [name, method] of Object.entries(methods)) {
      const id = `${namespace}.${name}`;
      names.set(method, id);
      if (typeof method !== 'function') continue;
      const wrapped = params => {
        const options = {method: WRITES.has(name) ? 'POST' : 'GET', url: id, ...params, headers: {}};
        return send(options, () => answer(options, () => method(params), counts));
      };
      original.set(wrapped, method);
      names.set(wrapped, id);
      methods[name] = wrapped;
    }
  }
  const target = method => original.get(method) ?? method;
  const name = method => typeof method === 'string' ? method : names.get(method);
  const paginate = github.paginate;
  const iterator = paginate.iterator;
  github.paginate = async (method, params) => {
    const options = {method: 'GET', url: `paginate ${name(method)}`, ...params, headers: {}};
    return (await send(options, () => answer(options,
      async () => ({data: await paginate(target(method), params)}), counts))).data;
  };
  github.paginate.iterator = async function* (method, params) {
    const options = {method: 'GET', url: `iterator ${name(method)}`, ...params, headers: {}};
    const response = await send(options, () => answer(options, async () => {
      const pages = [];
      for await (const page of iterator(target(method), params)) pages.push(page);
      return {data: pages};
    }, counts));
    yield* response.data;
  };
  github.hook = hook;
  return counts;
}

module.exports = {pipeline, answer, install, etagOf};
