# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

import yaml
from artifact_workflow_test_support import evaluate

ROOT = Path(__file__).resolve().parents[3]
SCRIPT = '.github/resources/scripts/diagnose-api-control-plane.sh'


class ApiControlPlaneTest(unittest.TestCase):
    def test_only_failed_api_tests_collect_evidence(self) -> None:
        action = ROOT / '.github/actions/test-and-report/action.yml'
        steps = yaml.safe_load(action.read_text())['runs']['steps']
        probes = [s for s in steps if SCRIPT in s.get('run', '')]
        self.assertEqual(len(probes), 1)
        (probe,) = probes
        self.assertTrue(probe['continue-on-error'])
        self.assertEqual(
            probe['env']['CLUSTER_NAME'], '${{ inputs.cluster_name }}'
        )
        for directory, outcome, cancelled, expected in (
            ('api', 'failure', False, True),
            ('api', 'success', False, False),
            ('api', 'skipped', False, False),
            ('api', 'failure', True, False),
            ('integration', 'failure', False, False),
        ):
            self.assertEqual(
                evaluate(
                    probe['if'],
                    {
                        'inputs': {
                            'test_directory': f'./backend/test/v2/{directory}'
                        },
                        'steps': {'run-tests': {'outcome': outcome}},
                    },
                    {'cancelled': lambda: cancelled},
                ),
                expected,
            )

    @unittest.skipUnless(shutil.which('timeout'), 'requires GNU timeout')
    def test_filtered_evidence_survives_missing_metrics(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            docker = Path(directory) / 'docker'
            docker.write_text("""#!/bin/sh
[ "$1 $2" = "exec sample-control-plane" ] || exit 2
case "$3 $4" in
  "df "*) echo "80% /var/lib/etcd" ;;
  "cat /proc/pressure/io") echo 'some avg10=0.20' ;;
  "curl "*) [ "$METRICS" = up ] || exit 1
    echo 'etcd_disk_wal_fsync_duration_seconds_bucket{le="0.128"} 17'
    echo 'etcd_disk_backend_commit_duration_seconds_count 19'
    echo 'other_metric{key="PRIVATE"} 12' ;;
  "crictl ps")
    echo abc123abc123aaaa
    # --last includes stopped containers regardless of --all.
    case " $* " in *" --last 2 "*|*" --last=2 "*) echo def456def456bbbb ;; esac ;;
  "crictl logs")
    if [ "$8" = def456def456bbbb ]; then
      echo '2026-12-17T23:42:38.123Z {"msg":"failed","error":"etcdserver: request timed out","key":"PRIVATE"}' >&2
      exit 0
    fi
    echo '2026-12-17T23:42:37.123Z {"msg":"ok","request":"slow fdatasync PRIVATE"}'
    echo '2026-12-17T23:42:39.123Z {"msg":"apply request took too long","request":"PRIVATE"}'
    echo '2026-12-17T23:42:40.123Z {"msg":"slow fdatasync","path":"PRIVATE"}'
    echo '2026-12-17T23:42:41.123Z malformed slow disk PRIVATE' ;;
  *) exit 3 ;;
esac
""")
            docker.chmod(0o755)
            for metrics in ('up', 'down'):
                output = subprocess.check_output(
                    ['bash', ROOT / SCRIPT],
                    env=dict(
                        os.environ,
                        PATH=f'{directory}:{os.environ["PATH"]}',
                        METRICS=metrics,
                        CLUSTER_NAME='sample',
                    ),
                    stderr=subprocess.STDOUT,
                    text=True,
                    timeout=10,
                )
                self.assertIn('80%', output)
                self.assertIn('avg10=0.20', output)
                self.assertEqual('fsync_duration' in output, metrics == 'up')
                self.assertEqual('commit_duration' in output, metrics == 'up')
                self.assertIn(
                    'etcd 2026-12-17T23:42:39.123Z slow request', output
                )
                self.assertIn('etcd 2026-12-17T23:42:40.123Z slow disk', output)
                self.assertNotIn('23:42:37', output)
                self.assertNotIn('23:42:41', output)
                for component in ('etcd', 'kube-apiserver'):
                    current = f'=== {component} container abc123abc123 ==='
                    previous = f'=== {component} container def456def456 ==='
                    warning = f'{component} 2026-12-17T23:42:38.123Z etcd request timeout'
                    self.assertIn(current, output)
                    self.assertIn(f'{previous}\n{warning}', output)
                self.assertNotIn('abc123abc123aaaa', output)
                self.assertNotIn('def456def456bbbb', output)
                self.assertNotIn('PRIVATE', output)

    @unittest.skipUnless(shutil.which('timeout'), 'requires GNU timeout')
    def test_unreachable_node_is_bounded_and_best_effort(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            timeout = Path(directory) / 'timeout'
            timeout.write_text("""#!/bin/sh
echo "$*" >> calls
exit 124
""")
            timeout.chmod(0o755)
            output = subprocess.check_output(
                ['bash', ROOT / SCRIPT],
                cwd=directory,
                env=dict(
                    os.environ,
                    PATH=f'{directory}:{os.environ["PATH"]}',
                    CLUSTER_NAME='sample',
                ),
                text=True,
                timeout=5,
            )
            calls = (Path(directory) / 'calls').read_text().splitlines()
            self.assertTrue(calls)
            for call in calls:
                self.assertTrue(
                    call.startswith('-k 1 5 docker exec sample-control-plane ')
                )
            self.assertIn('etcd metrics unavailable', output)
            self.assertIn('kube-apiserver container unavailable', output)
