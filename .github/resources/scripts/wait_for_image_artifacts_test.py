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

import json
import os
from pathlib import Path
import subprocess
import tempfile
import textwrap
from typing import Optional
import unittest
from unittest import mock

SCRIPT = Path(__file__).with_name('wait-for-image-artifacts.sh')
ARTIFACTS = (
    'apiserver',
    'scheduledworkflow',
    'persistenceagent',
    'frontend',
    'metadata-writer',
    'viewer-crd-controller',
    'profile-controller',
    'visualization-server',
    'tensorboard',
    'cache-deployer',
    'cache-server',
    'metadata-envoy',
    'driver',
    'launcher',
    'runtime-base-images',
)


class WaitForImageArtifactsTest(unittest.TestCase):

    def _run(
        self,
        *,
        ready_after: int,
        interval: int = 0,
        ready_time: int = 0,
        load_tensorboard: bool = False,
        attempts: Optional[int] = 2,
        producer_jobs: tuple[tuple[str, str, str], ...] = (),
        jobs_api_fails: bool = False,
        missing_artifact: str = 'metadata-envoy',
        publication_grace_attempts: Optional[int] = None,
        producer_state_unavailable_extensions: Optional[int] = None,
        artifact_api_failures: tuple[int, ...] = (),
        failure_status: int = 429,
        failure_headers: tuple[str, ...] = (),
        artifact_api_timeout: int = 1200,
        accounting_fails: bool = False,
        artifact_rows=None,
    ) -> tuple[subprocess.CompletedProcess[str], int]:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fake_bin = root / 'bin'
            fake_bin.mkdir()
            counter = root / 'counter'
            counter.write_text('0', encoding='utf-8')
            clock = root / 'clock'
            clock.write_text('1000', encoding='utf-8')
            sleeps = root / 'sleeps'
            sleeps.touch()
            for name, body in {
                    'date': 'cat "$FAKE_CLOCK"',
                    'sleep':
                        'echo "$1" >> "$FAKE_SLEEPS"; '
                        'echo $(($(cat "$FAKE_CLOCK") + $1)) > "$FAKE_CLOCK"',
            }.items():
                command = fake_bin / name
                command.write_text(
                    '#!/usr/bin/env bash\n' + body + '\n', encoding='utf-8')
                command.chmod(0o755)
            if accounting_fails:
                fake_python = fake_bin / 'python3'
                fake_python.write_text('#!/usr/bin/env bash\nexit 17\n')
                fake_python.chmod(0o755)
            fake_gh = fake_bin / 'gh'
            fake_gh.write_text(
                textwrap.dedent('''\
                    #!/usr/bin/env bash
                    if [[ "$*" == *"/jobs?"* ]]; then
                      if [[ "$JOBS_API_FAILS" == "true" ]]; then
                        exit 1
                      fi
                      printf 'HTTP/2.0 200\\n\\n'
                      printf '%s\n' "$PRODUCER_JOBS"
                      exit 0
                    fi
                    count=$(cat "$GH_COUNTER")
                    count=$((count + 1))
                    echo "$count" > "$GH_COUNTER"
                    if [[ " $ARTIFACT_API_FAILURES " == *" $count "* ]]; then
                      if [[ "$*" == *"--include"* ]]; then
                        printf 'HTTP/2.0 %s\\n' "$FAILURE_STATUS"
                        if [[ -n "$FAILURE_HEADERS" ]]; then
                          printf '%s\\n' "$FAILURE_HEADERS"
                        fi
                        printf '\\n'
                      fi
                      exit 1
                    fi
                    if [[ "$*" == *"--include"* ]]; then
                      printf 'HTTP/2.0 200\\nETag: "inventory-%s"\\n\\n' "$count"
                    fi
                    if [[ -n "${ARTIFACT_FIXTURE:-}" ]]; then
                      while [[ "$1" != "--jq" ]]; do shift; done
                      jq -cr "$2" "$ARTIFACT_FIXTURE"
                      exit $?
                    fi
                    if (( count >= READY_AFTER || (READY_TIME > 0 && $(cat "$FAKE_CLOCK") >= READY_TIME) )); then
                      printf '%s\n' $ARTIFACT_NAMES
                    else
                      for artifact in $ARTIFACT_NAMES; do
                        if [[ "$artifact" != "$MISSING_ARTIFACT" ]]; then
                          echo "$artifact"
                        fi
                      done
                    fi
                '''),
                encoding='utf-8',
            )
            fake_gh.chmod(0o755)

            environment = os.environ.copy()
            environment.pop('WAIT_ATTEMPTS', None)
            environment.update({
                'LOAD_TENSORBOARD_IMAGE':
                    str(load_tensorboard).lower(),
                'ARTIFACT_NAMES':
                    ' '.join(ARTIFACTS),
                'GH_COUNTER':
                    str(counter),
                'FAKE_CLOCK':
                    str(clock),
                'FAKE_SLEEPS':
                    str(sleeps),
                'ARTIFACT_API_FAILURES':
                    ' '.join(str(value) for value in artifact_api_failures),
                'FAILURE_STATUS':
                    str(failure_status),
                'FAILURE_HEADERS':
                    '\n'.join(failure_headers),
                'ARTIFACT_API_TIMEOUT_SECONDS':
                    str(artifact_api_timeout),
                'GITHUB_REPOSITORY':
                    'kubeflow/pipelines',
                'GITHUB_RUN_ID':
                    '123',
                'JOBS_API_FAILS':
                    str(jobs_api_fails).lower(),
                'MISSING_ARTIFACT':
                    missing_artifact,
                'PATH':
                    f'{fake_bin}{os.pathsep}{environment["PATH"]}',
                'PRODUCER_JOBS':
                    '\n'.join('\t'.join(producer_job)
                              for producer_job in producer_jobs),
                'READY_TIME':
                    str(ready_time),
                'READY_AFTER':
                    str(ready_after),
                'WAIT_INTERVAL_SECONDS':
                    str(interval),
            })
            if artifact_rows is not None:
                payload = root / 'artifact-inventory.json'
                payload.write_text(
                    json.dumps({
                        'total_count': len(artifact_rows),
                        'artifacts': artifact_rows,
                    }))
                environment.update(
                    ARTIFACT_FIXTURE=str(payload),
                    RECORD_IMAGE_ARTIFACT_RECEIPT='true',
                    GITHUB_OUTPUT=str(root / 'outputs'),
                    GITHUB_RUN_ATTEMPT='2')
            if attempts is not None:
                environment['WAIT_ATTEMPTS'] = str(attempts)
            if publication_grace_attempts is not None:
                environment['PUBLICATION_GRACE_ATTEMPTS'] = str(
                    publication_grace_attempts)
            if producer_state_unavailable_extensions is not None:
                environment['PRODUCER_STATE_UNAVAILABLE_EXTENSIONS'] = str(
                    producer_state_unavailable_extensions)
            result = subprocess.run(
                ['bash', str(SCRIPT)],
                capture_output=True,
                text=True,
                check=False,
                env=environment,
            )
            self.sleep_delays = [
                int(value)
                for value in sleeps.read_text().splitlines()
                if int(value) > 0
            ]
            return result, int(counter.read_text(encoding='utf-8'))

    def test_readiness_rejects_listed_but_expired_driver_on_retry(self):
        rows = [
            dict(
                name=name,
                id=index,
                expired=name == 'driver',
                created_at='2026-12-01T12:00:00Z',
                expires_at='2026-12-02T12:00:00Z')
            for index, name in enumerate(ARTIFACTS, 1)
        ]
        result, _ = self._run(
            ready_after=1,
            attempts=1,
            artifact_rows=rows,
            producer_jobs=(
                ('build / image-build (driver, backend/Dockerfile.driver, .)',
                 'completed', 'success'),),
            publication_grace_attempts=1)
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertIn('KFP run-local image artifact unavailable', result.stdout)
        self.assertIn('"reason":"expired"', result.stdout)
        self.assertIn('"artifact_name":"driver"', result.stdout)

    def test_readiness_quota_failure_is_never_recoverable_artifact_loss(self):
        for status in (403, 429):
            with self.subTest(status=status):
                result, _ = self._run(
                    ready_after=1,
                    attempts=1,
                    artifact_rows=[],
                    artifact_api_failures=(1,),
                    failure_status=status,
                    failure_headers=('X-RateLimit-Remaining: 0',),
                    artifact_api_timeout=1)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn('API wait budget', result.stderr)
                self.assertNotIn('KFP run-local image artifact unavailable',
                                 result.stdout + result.stderr)

    def test_succeeds_when_all_artifacts_are_available(self):
        result, attempts = self._run(ready_after=1)

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(
            f'All {len(ARTIFACTS) - 1} branch image artifacts are available',
            result.stdout)
        self.assertEqual(attempts, 1)

    def test_unchanged_inventory_skips_polls_within_the_same_wait_window(self):
        result, calls = self._run(
            ready_after=99, ready_time=1050, interval=10, attempts=6)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.sleep_delays, [10, 20, 20])
        self.assertEqual(calls, 4)

    def test_publication_grace_keeps_its_last_check_at_the_deadline(self):
        result, calls = self._run(
            ready_after=99, ready_time=1030, interval=10, attempts=1)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.sleep_delays, [10, 20])
        self.assertEqual(calls, 3)

    def test_accounting_failure_preserves_wait_result(self):
        ready, _ = self._run(ready_after=1, accounting_fails=True)
        self.assertEqual(ready.returncode, 0, ready.stderr)
        failed, _ = self._run(
            ready_after=100,
            accounting_fails=True,
            producer_jobs=((
                "build / image-build (metadata-envoy, Dockerfile, .)",
                "completed",
                "failure",
            ),),
        )
        self.assertEqual(failed.returncode, 1, failed.stderr)
        self.assertIn("completed without publishing", failed.stderr)

    def test_accounts_subshell_artifact_polls_and_producer_pages(self):
        result, attempts = self._run(
            ready_after=3,
            producer_jobs=((
                "build / image-build (metadata-envoy, Dockerfile, .)",
                "in_progress",
                "",
            ),),
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        events = [
            json.loads(line)
            for line in result.stderr.splitlines()
            if line.startswith("{")
        ]
        summary = events[-1]
        self.assertEqual(summary["event"], "github_request_accounting")
        self.assertEqual(summary["invocations"], 4)
        self.assertEqual(summary["responses"], 4)
        self.assertEqual(
            summary["counts"],
            [
                {
                    "category": "artifacts",
                    "status": 200,
                    "count": 3
                },
                {
                    "category": "jobs",
                    "status": 200,
                    "count": 1
                },
            ],
        )
        self.assertEqual(attempts, 3)

    def test_non_viewer_lane_does_not_wait_for_tensorboard(self):
        result, attempts = self._run(
            ready_after=100, missing_artifact='tensorboard')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(attempts, 1)

    def test_viewer_lane_waits_for_tensorboard_producer(self):
        result, attempts = self._run(
            ready_after=4,
            load_tensorboard=True,
            missing_artifact='tensorboard',
            producer_jobs=((
                'build / image-build (tensorboard, backend/Dockerfile.tensorboard, .)',
                'in_progress', ''),))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(attempts, 4)
        self.assertIn('Extending image artifact wait', result.stdout)
        self.assertIn(
            f'All {len(ARTIFACTS)} branch image artifacts are available',
            result.stdout)

    def test_rejects_invalid_publication_grace(self):
        result, attempts = self._run(
            ready_after=1,
            publication_grace_attempts=0,
        )

        self.assertEqual(result.returncode, 2)
        self.assertIn('PUBLICATION_GRACE_ATTEMPTS must be a positive integer',
                      result.stderr)
        self.assertEqual(attempts, 0)

    def test_retries_until_artifacts_are_available(self):
        result, attempts = self._run(ready_after=2)

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('Waiting for branch image artifacts', result.stdout)
        self.assertEqual(attempts, 2)

    @mock.patch.dict(os.environ, {'WAIT_ATTEMPTS': '1'})
    def test_default_wait_exceeds_previous_ten_minute_budget(self):
        result, attempts = self._run(ready_after=21, attempts=None)

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('Waiting for branch image artifacts (20/40)',
                      result.stdout)
        self.assertEqual(attempts, 21)

    def test_fails_with_missing_artifact_names(self):
        result, attempts = self._run(ready_after=99, attempts=2)

        self.assertEqual(result.returncode, 1)
        self.assertIn(
            'Missing branch image artifacts after producer completion grace',
            result.stderr)
        self.assertIn('metadata-envoy', result.stderr)
        self.assertEqual(attempts, 5)

    def test_extends_wait_while_missing_producer_is_active(self):
        result, attempts = self._run(
            ready_after=3,
            attempts=2,
            producer_jobs=((
                'build / image-build (metadata-envoy, '
                'third_party/metadata_envoy/Dockerfile, .)',
                'in_progress',
                '',
            ),),
        )

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(
            'Extending image artifact wait; active producers: metadata-envoy',
            result.stdout)
        self.assertEqual(attempts, 3)

    def test_does_not_extend_for_an_unrelated_active_producer(self):
        result, attempts = self._run(
            ready_after=99,
            attempts=2,
            producer_jobs=((
                'build / image-build (apiserver, backend/Dockerfile, .)',
                'in_progress',
                '',
            ),),
        )

        self.assertEqual(result.returncode, 1)
        self.assertNotIn('Extending image artifact wait', result.stdout)
        self.assertEqual(attempts, 5)

    def test_fails_immediately_when_producer_completed_unsuccessfully(self):
        result, attempts = self._run(
            ready_after=99,
            attempts=2,
            producer_jobs=((
                'build / image-build (metadata-envoy, '
                'third_party/metadata_envoy/Dockerfile, .)',
                'completed',
                'failure',
            ),),
        )

        self.assertEqual(result.returncode, 1)
        self.assertIn('metadata-envoy:failure', result.stderr)
        self.assertEqual(attempts, 2)

    def test_allows_publication_grace_after_successful_producer(self):
        result, attempts = self._run(
            ready_after=4,
            attempts=2,
            producer_jobs=((
                'build / image-build (metadata-envoy, '
                'third_party/metadata_envoy/Dockerfile, .)',
                'completed',
                'success',
            ),),
        )

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('Allowing 3 publication grace intervals', result.stdout)
        self.assertEqual(attempts, 4)

    def test_matches_runtime_base_image_producer(self):
        result, attempts = self._run(
            ready_after=3,
            attempts=2,
            missing_artifact='runtime-base-images',
            producer_jobs=((
                'build / runtime-base-images',
                'queued',
                '',
            ),),
        )

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('active producers: runtime-base-images', result.stdout)
        self.assertEqual(attempts, 3)

    def test_extends_conservatively_when_producer_state_is_unavailable(self):
        result, attempts = self._run(
            ready_after=2,
            attempts=1,
            jobs_api_fails=True,
        )

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(
            'Extending image artifact wait because producer state is unavailable',
            result.stdout)
        self.assertEqual(attempts, 2)

    def test_fails_after_bounded_producer_state_api_fallback(self):
        result, attempts = self._run(
            ready_after=99,
            attempts=1,
            jobs_api_fails=True,
            producer_state_unavailable_extensions=1,
        )

        self.assertEqual(result.returncode, 1)
        self.assertIn('producer state remains unavailable', result.stderr)
        self.assertIn('metadata-envoy', result.stderr)
        self.assertEqual(attempts, 2)

    def test_api_outage_does_not_consume_publication_grace(self):
        result, calls = self._run(
            ready_after=4,
            attempts=1,
            artifact_api_failures=(2, 3),
            publication_grace_attempts=1,
            producer_jobs=(
                ('build / image-build (metadata-envoy, Dockerfile, .)',
                 'completed', 'success'),),
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, 4)
        self.assertEqual(self.sleep_delays, [60, 120])

    def test_honors_longest_rate_limit_header(self):
        result, calls = self._run(
            ready_after=2,
            artifact_api_failures=(1,),
            failure_status=403,
            failure_headers=('Retry-After: 180', 'X-RateLimit-Remaining: 0',
                             'X-RateLimit-Reset: 1240'),
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, 2)
        self.assertEqual(self.sleep_delays, [240])

    def test_does_not_poll_before_long_retry_after(self):
        result, calls = self._run(
            ready_after=2,
            artifact_api_failures=(1,),
            failure_headers=('Retry-After: 1200',),
        )
        self.assertEqual(result.returncode, 1)
        self.assertEqual(calls, 1)
        self.assertEqual(self.sleep_delays, [])
        self.assertIn('exceeds the remaining API wait budget', result.stderr)

    def test_repeated_api_failures_have_bounded_backoff(self):
        result, calls = self._run(
            ready_after=99,
            artifact_api_failures=tuple(range(1, 10)),
            artifact_api_timeout=800,
        )
        self.assertEqual(result.returncode, 1)
        self.assertEqual(calls, 5)
        self.assertEqual(self.sleep_delays, [60, 120, 240, 300])
        self.assertIn('Artifact inventory remains unavailable', result.stderr)
        self.assertNotIn('Missing branch image artifacts', result.stderr)

    def test_successful_inventory_resets_api_backoff(self):
        result, calls = self._run(
            ready_after=4,
            attempts=10,
            artifact_api_failures=(1, 3),
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, 4)
        self.assertEqual(self.sleep_delays, [60, 60])

    def test_permission_failure_does_not_retry(self):
        result, calls = self._run(
            ready_after=2,
            artifact_api_failures=(1,),
            failure_status=403,
        )
        self.assertEqual(result.returncode, 1)
        self.assertEqual(calls, 1)
        self.assertEqual(self.sleep_delays, [])
        self.assertIn('actions:read', result.stderr)

    def test_rejects_invalid_api_timeout(self):
        result, calls = self._run(ready_after=1, artifact_api_timeout=0)
        self.assertEqual(result.returncode, 2)
        self.assertEqual(calls, 0)


if __name__ == '__main__':
    unittest.main()
