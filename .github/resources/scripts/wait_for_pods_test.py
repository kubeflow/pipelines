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

import importlib.util
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

SCRIPT_DIR = Path(__file__).parent / 'kfp-readiness'


class ReadinessInterpreterTest(unittest.TestCase):
    def run_readiness(self, pip_status: int) -> tuple[int, list[str]]:
        with tempfile.TemporaryDirectory() as tmp:
            interpreter = Path(tmp) / 'readiness python'
            interpreter.write_text(
                '#!/bin/sh\nprintf "%s\\n" "$*" >> "$CALLS"\n'
                'if [ "$1" = "-m" ]; then exit "$PIP_STATUS"; fi\n'
            )
            interpreter.chmod(0o755)
            calls = Path(tmp) / 'calls'
            result = subprocess.run(
                [
                    '/bin/bash',
                    '-c',
                    'source "$1"; wait_for_pods || exit $?',
                    'bash',
                    str(SCRIPT_DIR.parent / 'helper-functions.sh'),
                ],
                env={
                    **os.environ,
                    'PATH': tmp,
                    'CALLS': str(calls),
                    'PIP_STATUS': str(pip_status),
                    'KFP_READINESS_PYTHON': str(interpreter),
                },
                check=False,
            )
            return result.returncode, calls.read_text().splitlines()

    def test_runs_with_configured_interpreter_and_no_python_on_path(
        self,
    ) -> None:
        status, calls = self.run_readiness(pip_status=0)
        self.assertEqual(status, 0)
        install, run = calls
        self.assertTrue(install.startswith('-m pip install '))
        self.assertEqual(run, str(SCRIPT_DIR / 'wait_for_pods.py'))

    def test_install_failure_stops_before_pod_readiness(self) -> None:
        status, calls = self.run_readiness(pip_status=37)
        self.assertEqual(status, 37)
        self.assertEqual(len(calls), 1)
        self.assertTrue(calls[0].startswith('-m pip install '))


class WaitForPodsTest(unittest.TestCase):
    def setUp(self):
        spec = importlib.util.spec_from_file_location(
            'wait_for_pods', SCRIPT_DIR / 'wait_for_pods.py'
        )
        assert spec is not None and spec.loader is not None
        self.module = importlib.util.module_from_spec(spec)
        # Import the real readiness and diagnostics code without cluster access.
        with (
            mock.patch.dict(
                sys.modules,
                {
                    'kubernetes': mock.MagicMock(),
                    'urllib3': mock.MagicMock(),
                },
            ),
            mock.patch.object(sys, 'path', [str(SCRIPT_DIR), *sys.path]),
        ):
            spec.loader.exec_module(self.module)
        self.module.client.exceptions.ApiException = RuntimeError
        self.module.urllib3.exceptions.HTTPError = ConnectionError

    def test_migration_preserves_first_observed_restart(self) -> None:
        api = self.module.v1
        with (
            tempfile.TemporaryDirectory() as tmp,
            mock.patch.dict(os.environ, {'KFP_MIGRATION_DIAGNOSTICS': tmp}),
        ):
            for container in ('mysql', 'ml-pipeline-api-server'):
                status = SimpleNamespace(
                    name=container,
                    ready=False,
                    restart_count=1,
                    state=SimpleNamespace(waiting=None),
                )
                pod = SimpleNamespace(
                    metadata=SimpleNamespace(
                        name=container + '-pod', labels={}, uid='uid'
                    ),
                    status=SimpleNamespace(
                        phase='Running',
                        container_statuses=[status],
                        init_container_statuses=[],
                    ),
                )
                api.list_namespaced_pod.return_value.items = [pod]
                api.read_namespaced_pod_log.reset_mock()
                api.read_namespaced_pod_log.return_value = 'first exit'
                self.module.get_pod_statuses()
                status.restart_count = 2
                self.module.get_pod_statuses()
                api.read_namespaced_pod_log.assert_called_once()
                self.assertTrue(
                    api.read_namespaced_pod_log.call_args.kwargs['previous']
                )
                self.assertEqual(
                    (
                        Path(tmp) / (pod.metadata.name + '-previous.log')
                    ).read_text(),
                    'first exit',
                )

    def test_partial_restart_log_write_allows_next_poll_to_retry(self) -> None:
        status = SimpleNamespace(name='mysql', restart_count=1)
        read = self.module.v1.read_namespaced_pod_log
        read.return_value = 'complete log'
        write = Path.write_text

        def interrupted(path: Path, data: str) -> None:
            write(path, data[:3])
            raise OSError('interrupted write')

        with tempfile.TemporaryDirectory() as tmp:
            with (
                mock.patch.object(Path, 'write_text', interrupted),
                self.assertLogs(level='WARNING'),
            ):
                self.module.preserve_restart_log(tmp, 'mysql-test', status)
            self.assertEqual(list(Path(tmp).iterdir()), [])
            self.module.preserve_restart_log(tmp, 'mysql-test', status)
            path = Path(tmp) / 'mysql-test-previous.log'
            self.assertEqual(path.read_text(), 'complete log')
            self.assertEqual(read.call_count, 2)

    def test_invalid_utf8_in_previous_log_does_not_block_readiness(
        self,
    ) -> None:
        read = self.module.v1.read_namespaced_pod_log
        read.side_effect = UnicodeDecodeError(
            'utf-8', bytes([255]), 0, 1, 'invalid byte'
        )
        status = SimpleNamespace(name='mysql', restart_count=1)
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertLogs(level='WARNING'):
                self.module.preserve_restart_log(tmp, 'mysql-test', status)
            self.assertFalse(list(Path(tmp).iterdir()))

    def test_missing_previous_log_does_not_block_readiness(self) -> None:
        read = self.module.v1.read_namespaced_pod_log
        read.side_effect = RuntimeError('previous container unavailable')
        with tempfile.TemporaryDirectory() as tmp:
            status = SimpleNamespace(name='mysql', restart_count=0)
            self.module.preserve_restart_log(tmp, 'mysql-test', status)
            read.assert_not_called()
            status.restart_count = 1
            with self.assertLogs(level='WARNING'):
                self.module.preserve_restart_log(tmp, 'mysql-test', status)
            self.assertFalse(list(Path(tmp).iterdir()))

    def test_agent_classification_preserves_readiness_and_diagnostics(self):
        component_label = 'workflows.argoproj.io/component'
        cases = [
            ('workflow-agent', {component_label: 'agent'}, True),
            ('renamed-workflow-pod', {component_label: 'agent'}, True),
            ('custom-agent', None, False),
            ('custom-agent', {}, False),
            ('custom-agent', {component_label: 'controller'}, False),
            ('ml-pipeline-persistenceagent-abc', None, False),
            ('workflow-system-container-executor', None, True),
        ]
        ready_pod = SimpleNamespace(
            metadata=SimpleNamespace(
                name='ml-pipeline-abc', uid='ready', labels=None
            ),
            status=SimpleNamespace(
                phase='Running',
                container_statuses=[
                    SimpleNamespace(
                        name='main',
                        ready=True,
                        state=SimpleNamespace(waiting=None),
                    )
                ],
                init_container_statuses=None,
            ),
        )
        for name, labels, excluded in cases:
            with self.subTest(name=name, labels=labels):
                pending_pod = SimpleNamespace(
                    metadata=SimpleNamespace(
                        name=name, uid='pending', labels=labels
                    ),
                    status=SimpleNamespace(
                        phase='Pending',
                        container_statuses=[
                            SimpleNamespace(
                                name='main',
                                ready=False,
                                state=SimpleNamespace(
                                    waiting=SimpleNamespace(
                                        reason='ContainerCreating',
                                        message='starting',
                                    )
                                ),
                            )
                        ],
                        init_container_statuses=None,
                    ),
                )
                self.module.v1.list_namespaced_pod.return_value = (
                    SimpleNamespace(items=[ready_pod, pending_pod])
                )

                statuses, diagnostic_pods = self.module.get_pod_statuses()

                self.assertEqual(self.module.all_pods_ready(statuses), excluded)
                self.assertEqual(
                    set(statuses),
                    {'ml-pipeline-abc'}
                    if excluded
                    else {'ml-pipeline-abc', name},
                )
                self.assertEqual(
                    diagnostic_pods, set() if excluded else {(name, 'pending')}
                )
                if not excluded:
                    self.assertEqual(
                        statuses[name],
                        (
                            'Pending',
                            0,
                            1,
                            [
                                'Waiting on Container: main - ContainerCreating: starting'
                            ],
                        ),
                    )


if __name__ == '__main__':
    unittest.main()
