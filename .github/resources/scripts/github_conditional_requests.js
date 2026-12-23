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

// Revalidate repeated REST reads with ETags inside one trusted job.
// Every read still reaches GitHub. GitHub answers an unchanged resource with
// 304, which it does not charge to the primary rate limit, and the caller then
// receives a copy of the response this job already read for that exact request.
'use strict';

const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');

const MAX_BODY_BYTES = 8 * 1024 * 1024;
const UNKEYED_HEADERS = new Set(['authorization', 'user-agent', 'if-none-match', 'if-modified-since']);
const CURRENT_HEADERS = /^(x-ratelimit-[a-z]+|x-github-request-id|date)$/;
const digest = value => crypto.createHash('sha256').update(value).digest('hex');

function stable(value) {
  if (Array.isArray(value)) return value.map(stable);
  if (value && typeof value === 'object') {
    return Object.fromEntries(Object.keys(value).sort().map(key => [key, stable(value[key])]));
  }
  return value;
}

// The route template and its parameters identify one request. Transport
// settings and credentials are excluded; ETags are only reused within the job
// that received them, which has a single token.
function requestKey(options) {
  const {request, headers = {}, ...route} = options;
  const keyed = Object.fromEntries(Object.entries(headers)
    .map(([name, value]) => [name.toLowerCase(), value])
    .filter(([name]) => !UNKEYED_HEADERS.has(name)));
  return digest(JSON.stringify(stable({...route, headers: keyed})));
}

function conditional(options) {
  if (options?.method !== 'GET' || typeof options.url !== 'string') return false;
  // Leave a caller's own validators alone.
  return !Object.keys(options.headers || {}).some(name =>
    ['if-none-match', 'if-modified-since'].includes(name.toLowerCase()));
}

function pageSize(options) {
  const size = Number(options.per_page ?? /[?&]per_page=(\d+)/.exec(options.url)?.[1]);
  return Number.isSafeInteger(size) && size > 0 ? size : null;
}

// GitHub's ETag covers a page's body, not its Link header. When a last page
// gains a successor without changing itself, its ETag stays the same and the
// 304 may omit Link, so the stored headers would end pagination before the
// new page. A page that could do that is always read unconditionally:
// - A page with a next link is safe: pagination continues to that page.
// - A bare array without one is never revalidated. Nothing in its body shows
//   whether it is full, and some endpoints ignore the requested page size.
// - A counted listing carries total_count in every page, so growth changes
//   the body. Its last page is still read again when it is full.
// - Anything else is a single resource and has no next page.
function mayHideNextPage(cached, options) {
  if (/rel="next"/.test(cached.headers.link || '')) return false;
  const data = cached.data;
  if (Array.isArray(data)) return true;
  if (!('total_count' in data) && !('total_commits' in data)) return false;
  const size = pageSize(options);
  return size === null || Object.values(data).some(list => Array.isArray(list) && list.length >= size);
}

// Like the workflow inventory cache, entries live in this job's runner temp
// directory and are bound to the run attempt and this file's revision. Never
// restore them from Actions artifacts or caches, or from PR-executed code.
function jobDirectory(env = process.env) {
  const {RUNNER_TEMP, GITHUB_RUN_ID, GITHUB_RUN_ATTEMPT} = env;
  if (!RUNNER_TEMP || !GITHUB_RUN_ID || !GITHUB_RUN_ATTEMPT) return null;
  return path.join(RUNNER_TEMP, 'kfp-ci-conditional-requests', digest(JSON.stringify(
    [GITHUB_RUN_ID, GITHUB_RUN_ATTEMPT, digest(fs.readFileSync(__filename))])));
}

function valid(entry) {
  return typeof entry?.etag === 'string' && entry.etag !== '' && entry.status === 200 &&
    typeof entry.data === 'string' && entry.headers !== null && typeof entry.headers === 'object';
}

function createStore(directory = jobDirectory()) {
  const memory = new Map();
  return {
    read(key) {
      if (memory.has(key)) return memory.get(key);
      if (!directory) return null;
      const filename = path.join(directory, `${key}.json`);
      if (!fs.existsSync(filename)) return null;
      const envelope = JSON.parse(fs.readFileSync(filename, 'utf8'));
      if (envelope.digest !== digest(envelope.entry)) throw Error('Corrupt conditional request entry');
      const entry = JSON.parse(envelope.entry);
      if (!valid(entry)) throw Error('Invalid conditional request entry');
      memory.set(key, entry);
      return entry;
    },
    write(key, entry) {
      memory.set(key, entry);
      if (!directory) return;
      fs.mkdirSync(directory, {recursive: true, mode: 0o700});
      const filename = path.join(directory, `${key}.json`);
      const temporary = `${filename}.${process.pid}.tmp`;
      const text = JSON.stringify(entry);
      fs.writeFileSync(temporary, JSON.stringify({entry: text, digest: digest(text)}), {mode: 0o600});
      fs.renameSync(temporary, filename);
    },
    remove(key) {
      memory.delete(key);
      if (directory) fs.rmSync(path.join(directory, `${key}.json`), {force: true});
    },
  };
}

// Keep a response only if a later read may send its validator. `stored` says
// an older entry exists; it is replaced, or removed when this response is one
// that is never revalidated, so nothing is serialized or written for it.
function remember(store, key, response, options, stored) {
  try {
    const etag = response?.headers?.etag;
    const data = response?.data;
    // Missing, oversized or non-JSON responses are simply never revalidated.
    if (response?.status === 200 && typeof etag === 'string' && etag && data !== null && typeof data === 'object' &&
        !mayHideNextPage(response, options)) {
      const text = JSON.stringify(data);
      if (Buffer.byteLength(text) <= MAX_BODY_BYTES) {
        store.write(key, {etag, status: 200, url: response.url, headers: {...response.headers}, data: text});
        return;
      }
    }
    if (stored) store.remove(key);
  } catch { /* A storage failure only costs the next request its 304. */ }
}

async function withConditionalRequests(github, operation, {store = createStore()} = {}) {
  if (typeof github?.hook?.wrap !== 'function' || typeof github.hook.remove !== 'function') {
    return await operation();
  }
  const hook = async (request, options) => {
    if (!conditional(options)) return request(options);
    let key;
    let cached = null;
    let stored = false;
    try {
      key = requestKey(options);
      const entry = store.read(key);
      stored = entry !== null;
      // Parse before sending the validator so a 304 can always be answered.
      if (valid(entry)) cached = {...entry, data: JSON.parse(entry.data)};
      if (cached && mayHideNextPage(cached, options)) cached = null;
    } catch {
      // Interrupted or corrupt entries are misses, and are replaced or removed.
      cached = null;
      stored = true;
    }
    if (!key) return request(options);
    if (!cached) {
      const response = await request(options);
      remember(store, key, response, options, stored);
      return response;
    }
    // Keep the earlier response's pagination and media headers, with the
    // quota and request identity GitHub reported for this revalidation.
    const reuse = notModified => ({status: cached.status, url: cached.url, data: cached.data,
      headers: {...cached.headers, ...Object.fromEntries(Object.entries(notModified?.headers || {})
        .filter(([name]) => CURRENT_HEADERS.test(name)))}});
    let response;
    // Octokit binds every hook to one shared options object, so inner hooks
    // and the transport only see a validator that is set on that object.
    const headers = options.headers;
    options.headers = {...headers, 'if-none-match': cached.etag};
    try {
      response = await request(options);
    } catch (error) {
      // Octokit reports 304 as an error. Every other failure is the caller's.
      if (error?.status === 304) return reuse(error.response);
      throw error;
    } finally {
      options.headers = headers;
    }
    if (response?.status === 304) return reuse(response);
    remember(store, key, response, options, true);
    return response;
  };
  github.hook.wrap('request', hook);
  try {
    return await operation();
  } finally {
    try {
      github.hook.remove('request', hook);
    } catch { /* Hook cleanup must not replace the operation's error. */ }
  }
}

module.exports = {withConditionalRequests, createStore, requestKey};
