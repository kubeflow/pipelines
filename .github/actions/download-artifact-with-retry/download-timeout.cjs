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
'use strict';

// This preload runs in the download action, once per attempt. Shared image
// bundles can arrive concurrently. A byte on any transfer counts as progress.
const limit = process.env.KFP_DOWNLOAD_IDLE_SECONDS;
if (limit) {
  const fs = require('node:fs');
  const diagnostics = require('node:diagnostics_channel');
  const seconds = Number(limit);
  if (!Number.isInteger(seconds) || seconds < 1 || seconds * 1000 > 0x7fffffff) {
    throw new Error('Invalid artifact download idle timeout');
  }
  const attempt = process.env.CI_HTTP_ACCOUNTING_SCOPE === 'artifact_retry' ? 'retry' : 'primary';
  const start = performance.now();
  let lastProgress = start;
  let bytes = 0;

  function report(label) {
    const now = performance.now();
    const rate = Math.round(bytes * 1000 / Math.max(1, now - start));
    const idle = Math.round((now - lastProgress) / 1000);
    fs.writeSync(1, `${label} bytes=${bytes} bytes_per_second=${rate} idle_seconds=${idle}\n`);
  }

  const name = `Artifact download ${attempt}`;
  const onExit = () => report(`${name} finished`);
  const timer = setTimeout(() => {
    process.off('exit', onExit);
    report(`::warning::${name} stalled for ${seconds}s`);
    process.exit(1);
  }, seconds * 1000).unref();

  // actions/download-artifact v8 pipes native HTTP responses into extraction.
  // Attaching a data listener before the client resumes would drain the body.
  diagnostics.subscribe('http.client.response.finish', ({request, response}) => {
    if (request.method !== 'GET' || response.statusCode !== 200) return;
    response.once('resume', () => {
      response.on('data', chunk => {
        if (!chunk.length) return;
        bytes += chunk.length;
        lastProgress = performance.now();
        timer.refresh();
      });
    });
  });

  console.log(`${name} started (idle limit ${seconds}s)`);
  setInterval(() => report(name), 60_000).unref();
  process.once('exit', onExit);
}
