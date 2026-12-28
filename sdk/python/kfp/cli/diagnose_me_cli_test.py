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
"""Tests for kfp diagnose-me CLI."""

import json
import unittest
from typing import List, Tuple
from unittest import mock

from click import testing

from kfp.cli import diagnose_me_cli
from kfp.cli.diagnose_me import dev_env, gcp, kubernetes_cluster, utility


def _ok_response(stdout: str = 'ok') -> utility.ExecutorResponse:
    return utility.ExecutorResponse(stdout=stdout, stderr='', return_code=0)


class DiagnoseMeCliTest(unittest.TestCase):
    def _run_diagnose_me(
        self, args: List[str]
    ) -> Tuple[testing.Result, mock.MagicMock]:
        runner = testing.CliRunner()
        version_response = _ok_response(
            stdout=json.dumps(
                {
                    'Google Cloud SDK': '1.0',
                    'gsutil': '1.0',
                    'kubectl': '1.0',
                }
            )
        )
        with (
            mock.patch.object(
                gcp,
                'get_gcp_configuration',
                side_effect=lambda cmd, **kwargs: (
                    version_response
                    if cmd == gcp.Commands.GET_GCLOUD_VERSION
                    and not kwargs.get('human_readable')
                    else _ok_response()
                ),
            ),
            mock.patch.object(
                kubernetes_cluster,
                'execute_kubectl_command',
                return_value=_ok_response(),
            ) as mock_exec,
            mock.patch.object(
                dev_env,
                'get_dev_env_configuration',
                return_value=_ok_response(),
            ),
        ):
            result = runner.invoke(diagnose_me_cli.diagnose_me, args)
        return result, mock_exec

    def test_forwards_short_namespace_flag(self) -> None:
        result, mock_exec = self._run_diagnose_me(['-n', 'kubeflow'])
        self.assertEqual(result.exit_code, 0, result.output)
        expected = [
            mock.call(['config', 'view'], True),
            mock.call(['get', 'pods', '--namespace', 'kubeflow'], True),
            mock.call(['get', 'pvc', '--namespace', 'kubeflow'], True),
            mock.call(['get', 'pv', '--namespace', 'kubeflow'], True),
            mock.call(['get', 'secrets', '--namespace', 'kubeflow'], True),
            mock.call(['get', 'services', '--namespace', 'kubeflow'], True),
            mock.call(['version'], True),
            mock.call(['get', 'configmaps', '--namespace', 'kubeflow'], True),
        ]
        self.assertEqual(mock_exec.call_args_list, expected)

    def test_forwards_long_namespace_flag(self) -> None:
        result, mock_exec = self._run_diagnose_me(
            ['--namespace', 'team-a', '--json']
        )
        self.assertEqual(result.exit_code, 0, result.output)
        expected = [
            mock.call(['config', 'view'], False),
            mock.call(['get', 'pods', '--namespace', 'team-a'], False),
            mock.call(['get', 'pvc', '--namespace', 'team-a'], False),
            mock.call(['get', 'pv', '--namespace', 'team-a'], False),
            mock.call(['get', 'secrets', '--namespace', 'team-a'], False),
            mock.call(['get', 'services', '--namespace', 'team-a'], False),
            mock.call(['version'], False),
            mock.call(['get', 'configmaps', '--namespace', 'team-a'], False),
        ]
        self.assertEqual(mock_exec.call_args_list, expected)

    def test_defaults_to_all_namespaces(self) -> None:
        result, mock_exec = self._run_diagnose_me([])
        self.assertEqual(result.exit_code, 0, result.output)
        expected = [
            mock.call(['config', 'view'], True),
            mock.call(['get', 'pods', '--all-namespaces'], True),
            mock.call(['get', 'pvc', '--all-namespaces'], True),
            mock.call(['get', 'pv', '--all-namespaces'], True),
            mock.call(['get', 'secrets', '--all-namespaces'], True),
            mock.call(['get', 'services', '--all-namespaces'], True),
            mock.call(['version'], True),
            mock.call(['get', 'configmaps', '--all-namespaces'], True),
        ]
        self.assertEqual(mock_exec.call_args_list, expected)


if __name__ == '__main__':
    unittest.main()
