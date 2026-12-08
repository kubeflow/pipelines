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

from contextlib import redirect_stdout
import datetime
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

import run_local_image_artifacts as evidence

NOW = 1796500000
RUN = 47123


def artifact(name='driver', artifact_id=30, expired=False):

    def iso(seconds):
        return datetime.datetime.fromtimestamp(
            seconds, datetime.timezone.utc).isoformat()

    return dict(
        name=name,
        id=artifact_id,
        expired=expired,
        created_at=iso(NOW - 600),
        expires_at=iso(NOW + 86000))


class RunLocalEvidenceTest(unittest.TestCase):

    def inventory(self, rows, total=None):
        return evidence.inventory([
            json.dumps({
                'total_count': len(rows) if total is None else total,
                'artifacts': rows,
            })
        ])

    def test_expired_and_missing_are_distinct(self):
        rows = self.inventory([artifact(expired=True)])
        self.assertEqual(
            evidence.unavailable(rows, ['driver']), ('expired', 'driver', 30))
        self.assertEqual(
            evidence.unavailable(rows, ['frontend']),
            ('missing', 'frontend', None))

    def test_successful_replacement_is_available(self):
        rows = self.inventory(
            [artifact(expired=True),
             artifact(artifact_id=40)])
        self.assertIsNone(evidence.unavailable(rows, ['driver']))

    def test_incomplete_and_ambiguous_inventory_cannot_authorize_rebuild(self):
        for rows, total in [([], 1), ([artifact(), artifact()], 2),
                            ([artifact(expired='false')], 1)]:
            with self.subTest(rows=rows), self.assertRaises(ValueError):
                self.inventory(rows, total)

    def test_retry_age_and_earliest_expiry(self):
        rows = self.inventory([artifact()])
        receipt = evidence.receipt(rows, ['driver'], RUN, 1, NOW)
        self.assertFalse(evidence.needs_check(receipt, RUN, 2, NOW + 100))
        self.assertTrue(evidence.needs_check(receipt, RUN, 2, NOW + 86000))
        self.assertTrue(evidence.needs_check(None, RUN, 2, NOW))
        self.assertTrue(evidence.needs_check(receipt, RUN + 1, 2, NOW))

    def run_cli(self,
                mode,
                *,
                previous=None,
                rows=None,
                api_error=False,
                directory='/absent'):
        output = io.StringIO()
        with mock.patch.dict(
                os.environ, {
                    'GITHUB_RUN_ID': str(RUN),
                    'GITHUB_RUN_ATTEMPT': '3',
                    'IMAGE_ARTIFACT_RECEIPT': json.dumps(previous),
                    'IMAGE_DIRECTORY': directory
                }), mock.patch.object(
                    sys, 'argv', ['script', mode, 'driver']), mock.patch.object(
                        evidence.time, 'time',
                        return_value=NOW), mock.patch.object(
                            evidence, 'inspect_live', return_value=rows or
                            []) as lookup, redirect_stdout(output):
            if api_error:
                lookup.side_effect = subprocess.CalledProcessError(1, ['gh'])
            code = evidence.main()
        return code, output.getvalue(), lookup.call_count

    def test_fresh_rebuild_receipt_skips_rest_preflight_on_retry(self):
        rows = self.inventory([artifact()])
        for producer_attempt in (1, 3):
            with self.subTest(producer_attempt=producer_attempt):
                prev = evidence.receipt(rows, ['driver'], RUN, producer_attempt,
                                        NOW - 120)
                code, output, calls = self.run_cli('preflight', previous=prev)
                self.assertEqual((code, calls), (0, 0))
                self.assertIn('oldest artifact age 600s', output)
                self.assertIn('verified 120s ago', output)

    def test_expired_receipt_rechecks_for_replacement_before_recovery(self):
        prev = evidence.receipt(
            self.inventory([artifact()]), ['driver'], RUN, 1, NOW - 300)
        prev['expires_at'] = NOW
        code, output, calls = self.run_cli(
            'preflight', previous=prev, rows=[artifact(artifact_id=50)])
        self.assertEqual((code, calls), (0, 1))
        self.assertNotIn('::error', output)
        for rows, reason, artifact_id in [([], 'missing', None),
                                          ([artifact(expired=True)], 'expired',
                                           30)]:
            code, output, calls = self.run_cli(
                'preflight', previous=prev, rows=rows)
            self.assertEqual((code, calls), (1, 1))
            annotation = next(line for line in output.splitlines()
                              if line.startswith('::error'))
            self.assertIn(
                'file=.github/workflows/image-builds.yml,title=KFP run-local image artifact unavailable::',
                annotation)
            self.assertEqual(
                json.loads(annotation.rsplit('::', 1)[1]),
                dict(
                    version=1,
                    reason=reason,
                    run_id=RUN,
                    run_attempt=3,
                    artifact_name='driver',
                    artifact_id=artifact_id))

    def test_preflight_quota_error_leaves_evidence_unclassified(self):
        code, output, calls = self.run_cli('preflight', api_error=True)
        self.assertEqual((code, calls), (0, 1))
        self.assertNotIn('::error', output)

    def test_partial_wildcard_download_checks_api_before_reporting(self):
        with tempfile.TemporaryDirectory() as directory:
            code, output, calls = self.run_cli('download', directory=directory)
            self.assertEqual((code, calls), (1, 1))
            self.assertIn('"reason":"missing"', output)
            code, output, calls = self.run_cli(
                'download', directory=directory, rows=[artifact()])
            self.assertEqual((code, calls), (1, 1))
            self.assertNotIn('::error', output)
            archive = Path(directory) / 'driver' / 'driver.tar'
            archive.parent.mkdir()
            archive.write_bytes(b'archive')
            self.assertEqual(
                self.run_cli('download', directory=directory), (0, '', 0))


if __name__ == '__main__':
    unittest.main()
