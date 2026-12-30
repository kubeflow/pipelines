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

import subprocess
import textwrap
import unittest
from pathlib import Path

SCRIPT = (
    Path(__file__).parents[3]
    / 'test'
    / 'seaweedfs'
    / 'namespace_isolation_test.sh'
)


class NamespaceIsolationCredentialWaitTest(unittest.TestCase):
    def _run(self, shell_body: str) -> subprocess.CompletedProcess[str]:
        return subprocess.run(
            [
                'bash',
                '-c',
                textwrap.dedent(f'''\
                    source "{SCRIPT}"
                    {shell_body}
                '''),
            ],
            capture_output=True,
            text=True,
            check=False,
        )

    def test_waits_for_both_profile_credentials(self):
        result = self._run("""
            kubectl() {
              if [[ "$*" == "get secret -n test-profile-1 mlpipeline-minio-artifact" ||
                    "$*" == "get secret -n test-profile-2 mlpipeline-minio-artifact" ]]; then
                return 0
              fi
              return 1
            }
            wait_for_credentials test-profile-1 test-profile-2
        """)

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(
            'Credentials found in all test Profile namespaces.', result.stdout
        )

    def test_timeout_reports_each_missing_profile_and_controller(self):
        result = self._run("""
            CREDENTIAL_TIMEOUT_SECONDS=0
            kubectl() {
              echo "kubectl $*"
              return 1
            }
            wait_for_credentials test-profile-1 test-profile-2
        """)

        self.assertEqual(result.returncode, 1)
        self.assertIn('credentials were not created within 0s', result.stdout)
        self.assertIn(
            'credential reconciliation diagnostics for test-profile-1',
            result.stdout,
        )
        self.assertIn(
            'credential reconciliation diagnostics for test-profile-2',
            result.stdout,
        )
        self.assertIn(
            'deployment/kubeflow-pipelines-profile-controller', result.stdout
        )

    def test_existing_namespace_is_left_untouched(self):
        result = self._run("""
            kubectl() {
                if [[ "$*" == "get namespace "* ]]; then
                    echo namespace/test-profile-1
                else
                    echo "unexpected modification"
                fi
            }
            create_profile test-profile-1 test-user-1@example.com
        """)
        self.assertEqual(result.returncode, 1)
        self.assertIn('refusing to reuse namespace', result.stdout)
        self.assertNotIn('unexpected modification', result.stdout)

    def test_recreation_requires_new_namespace_and_key(self):
        for uid, key, success in (
            ('old-uid', 'new-key', False),
            ('new-uid', 'old-key', False),
            ('new-uid', '', False),
            ('new-uid', 'new-key', True),
        ):
            with self.subTest(uid=uid, key=key):
                result = self._run(f"""
                    recreated=false
                    kubectl() {{
                        case "$*" in
                            "get namespace "*) if $recreated; then echo "{uid}"; else echo old-uid; fi ;;
                            "get secret "*) if $recreated; then echo "{key}"; else echo old-key; fi ;;
                            "delete profile "*) recreated=true ;;
                            "wait --for=delete "*) ;;
                            *) return 1 ;;
                        esac
                    }}
                    create_profile() {{ "$recreated"; }}
                    wait_for_credentials() {{ :; }}
                    wait_for_only_key() {{ [[ -n "$2" ]]; }}
                    verify_profile_recreation
                """)
                self.assertEqual(result.returncode == 0, success, result.stderr)
                self.assertNotIn('old-key', result.stderr)
                self.assertNotIn('new-key', result.stderr)

    def test_stale_listing_cannot_pass(self):
        result = self._run("""
            CREDENTIAL_TIMEOUT_SECONDS=1
            CREDENTIAL_POLL_INTERVAL_SECONDS=1
            kubectl() { cat >/dev/null; return 1; }
            wait_for_only_key test-profile-1 sample-identifier
        """)
        self.assertEqual(result.returncode, 1)
        self.assertIn('single active key', result.stdout)
        self.assertNotIn('sample-identifier', result.stderr)


if __name__ == '__main__':
    unittest.main()
