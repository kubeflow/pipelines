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
// Listings whose pages wrap their items with total_count on api.github.com.
const COUNTED = new Set(['actions.listWorkflowRunsForRepo', 'actions.listJobsForWorkflowRunAttempt',
  'checks.listForRef', 'repos.getCombinedStatusForRef']);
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
// its methods return. Paginated reads count as one single-page request per
// call, shaped like the page GitHub would return for that listing.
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
    const counted = COUNTED.has(name(method));
    const response = await send(options, () => answer(options, async () => {
      const items = await paginate(target(method), params);
      return {data: counted ? {total_count: items.length, items} : items};
    }, counts));
    return counted ? response.data.items : response.data;
  };
  github.paginate.iterator = async function* (method, params) {
    const options = {method: 'GET', url: `iterator ${name(method)}`, ...params, headers: {}};
    const response = await send(options, () => answer(options, async () => {
      const pages = [];
      for await (const page of iterator(target(method), params)) pages.push(page);
      return {data: COUNTED.has(name(method)) ? {total_count: pages.length, pages} : pages};
    }, counts));
    yield* (Array.isArray(response.data) ? response.data : response.data.pages);
  };
  github.hook = hook;
  return counts;
}

// A client that serves lists in pages and follows `Link` like Octokit's
// paginate: the first request carries the route and its parameters, later ones
// only the URL of the previous page's next link. As on api.github.com, the
// ETag covers a page's body, not its Link header, and a 304 carries no Link.
// A list is a bare array, or `{key, items}` for a `total_count` wrapper.
function paged(lists) {
  const counts = {charged: 0, notModified: 0, conditional: 0};
  const {hook, send} = pipeline();
  const serve = options => answer(options, async () => {
    const [route, query = ''] = options.url.split('?');
    const parameters = new URLSearchParams(query);
    const size = Number(options.per_page ?? parameters.get('per_page') ?? 30);
    const page = Number(options.page ?? parameters.get('page') ?? 1);
    const list = lists[route];
    const items = (Array.isArray(list) ? list : list.items).slice((page - 1) * size, page * size);
    const total = (Array.isArray(list) ? list : list.items).length;
    const headers = page * size < total
      ? {link: `<${route}?per_page=${size}&page=${page + 1}>; rel="next"`} : {};
    return structuredClone({headers,
      data: Array.isArray(list) ? items : {total_count: total, [list.key]: items}});
  }, counts);
  const paginate = async (route, parameters = {}) => {
    const results = [];
    let options = {method: 'GET', url: route, ...parameters, headers: {}};
    for (;;) {
      const response = await send(options, () => serve(options));
      const data = response.data;
      results.push(...(Array.isArray(data) ? data : Object.values(data).find(Array.isArray)));
      const next = /<([^<>]+)>;\s*rel="next"/.exec(response.headers.link || '');
      if (!next) return results;
      options = {method: 'GET', url: next[1], headers: {}};
    }
  };
  const timeline = '/repos/{owner}/{repo}/issues/{issue_number}/timeline';
  return {counts, github: {hook, paginate, rest: {issues: {listEventsForTimeline: timeline}}}};
}

module.exports = {pipeline, answer, install, paged, etagOf};
