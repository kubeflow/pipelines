#!/usr/bin/env python3
# Copyright 2026 The Kubeflow Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
"""Measure SARIF upload requests against local API and storage origins."""

from datetime import datetime
import json
import os
from pathlib import Path
import shutil
import subprocess
import unittest

HELPER = Path(__file__).with_name('node_http_accounting.cjs')

CLIENT = """
const http = require('node:http');
async function serve() {
  let used = 0;
  const server = http.createServer((request, response) => {
    used++;
    response.writeHead(request.method === 'POST' ? 202 : 200, {
      'x-ratelimit-resource': 'core', 'x-ratelimit-limit': 15000,
      'x-ratelimit-remaining': 15000 - used, 'x-ratelimit-used': used,
      'x-ratelimit-reset': 1900000000, 'x-private-info': 'secret-fixture'
    });
    response.end('secret-fixture');
  });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  return server;
}
(async () => {
  const api = await serve();
  const storage = await serve();
  try {
    const origin = server => 'http://127.0.0.1:' + server.address().port;
    process.env.GITHUB_API_URL = origin(api);
    require(process.argv[1]);
    for (const [method, path] of JSON.parse(process.argv[2])) {
      const host = path === 'storage' ? storage : api;
      const url = origin(host) + '/repos/secret-fixture/r/' + path + '?sig=secret-fixture';
      const response = await fetch(url, {method, headers: {authorization: 'Bearer secret-fixture'}});
      await response.text();
    }
  } finally {
    api.closeAllConnections();
    storage.closeAllConnections();
    api.close();
    storage.close();
  }
})().catch(error => { console.error(error); process.exitCode = 1; });
"""


@unittest.skipUnless(shutil.which('node'), 'Node.js is required')
class SarifRequestAccountingTest(unittest.TestCase):

    def measure(self, requests):
        result = subprocess.run(
            ['node', '-e', CLIENT,
             str(HELPER),
             json.dumps(requests)],
            env={
                **os.environ, 'CI_HTTP_ACCOUNTING_SCOPE': 'sarif_upload'
            },
            capture_output=True,
            text=True,
            check=True,
            timeout=20,
        )
        self.assertTrue(result.stdout.strip(),
                        'missing SARIF accounting record')
        self.assertNotIn('secret-fixture', result.stdout + result.stderr)
        self.assertNotIn('127.0.0.1', result.stdout + result.stderr)
        self.assertNotIn('/code-scanning/', result.stdout + result.stderr)
        return json.loads(result.stdout)

    def test_classifies_uploads_and_samples_only_api_responses(self):
        summary = self.measure([
            ('POST', 'code-scanning/analysis'),
            ('POST', 'code-scanning/sarifs'),
            ('GET', 'code-scanning/sarifs/secret-fixture'),
            ('GET', 'code-scanning/analysis/status'),
            ('GET', 'storage'),
        ])
        self.assertEqual(summary['scope'], 'sarif_upload')
        self.assertEqual(summary['measurement'], 'node_http_attempts')
        self.assertEqual(summary['requests'], 5)
        self.assertEqual(summary['rate_limits']['core']['observations'], 4)
        self.assertIn(
            {
                'method': 'GET',
                'category': 'other_http',
                'status': '200',
                'count': 1,
            },
            summary['counts'],
        )
        samples = summary['quota_samples']
        self.assertEqual(len(samples), 4)
        expected = [
            ('POST', 'sarif_uploads', '202'),
            ('POST', 'sarif_uploads', '202'),
            ('GET', 'sarif_uploads', '200'),
            ('GET', 'code_scanning_status', '200'),
        ]
        timestamps = []
        for used, (sample, (method, category,
                            status)) in enumerate(zip(samples, expected), 1):
            timestamp = datetime.fromisoformat(sample['at'].replace(
                'Z', '+00:00'))
            self.assertIsNotNone(timestamp.utcoffset())
            timestamps.append(timestamp)
            expected_fields = {
                'method': method,
                'category': category,
                'status': status,
                'resource': 'core',
                'limit': 15000,
                'remaining': 15000 - used,
                'used': used,
                'reset': 1900000000,
            }
            self.assertEqual({k: sample[k] for k in expected_fields},
                             expected_fields)
        self.assertEqual(timestamps, sorted(timestamps))

    def test_bounds_samples_and_preserves_full_counters(self):
        summary = self.measure([('GET', 'code-scanning/analysis/status')] * 67)
        self.assertEqual(len(summary['quota_samples']), 64)
        self.assertEqual(summary['quota_samples_omitted'], 3)
        self.assertEqual(summary['requests'], 67)
        self.assertEqual(summary['rate_limits']['core']['observations'], 67)
        self.assertEqual(summary['rate_limits']['core']['last']['used'], 67)


if __name__ == '__main__':
    unittest.main()
