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

// Composite steps cannot set timeout-minutes. Fail this Node action so the
// wrapper can clear partial files and retry exactly once.
const limit = process.env.KFP_DOWNLOAD_TIMEOUT_SECONDS;
if (limit) {
  const fs = require('node:fs');
  const seconds = Number(limit);
  if (!Number.isInteger(seconds) || seconds < 1 || seconds * 1000 > 0x7fffffff) {
    throw new Error('Invalid artifact download timeout');
  }
  const attempt = process.env.CI_HTTP_ACCOUNTING_SCOPE === 'artifact_retry' ? 'retry' : 'primary';
  console.log(`Artifact download ${attempt} started (limit ${seconds}s)`);
  setTimeout(() => {
    fs.writeSync(1, `::warning::Artifact download ${attempt} timed out after ${seconds}s\n`);
    process.exit(1);
  }, seconds * 1000).unref();
}
