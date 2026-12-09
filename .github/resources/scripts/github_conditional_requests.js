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
      const envelope = JSON.parse(fs.readFileSync(path.join(directory, `${key}.json`), 'utf8'));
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

function remember(store, key, response) {
  // Missing, oversized or non-JSON responses are simply never revalidated.
  try {
    const etag = response?.headers?.etag;
    const data = response?.data;
    if (response?.status === 200 && typeof etag === 'string' && etag && data !== null && typeof data === 'object') {
      const text = JSON.stringify(data);
      if (Buffer.byteLength(text) <= MAX_BODY_BYTES) {
        store.write(key, {etag, status: 200, url: response.url, headers: {...response.headers}, data: text});
        return;
      }
    }
    store.remove(key);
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
    try {
      key = requestKey(options);
      const entry = store.read(key);
      // Parse before sending the validator so a 304 can always be answered.
      if (valid(entry)) cached = {...entry, data: JSON.parse(entry.data)};
    } catch { /* Missing, interrupted or corrupt entries are misses. */ }
    if (!key) return request(options);
    if (!cached) {
      const response = await request(options);
      remember(store, key, response);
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
    remember(store, key, response);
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
