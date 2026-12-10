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

import sys
import types
import unittest
from typing import Dict
from unittest import mock

from click import testing

from kfp.cli import cli


def _installed(
    protocol: int = 1, version: str = '9.9.9'
) -> Dict[str, types.ModuleType]:
    """Returns stand-ins for the kfp-local package and its command module."""
    package = types.ModuleType('kfp_local')
    package.CLI_PROTOCOL = protocol
    package.__version__ = version
    command = types.ModuleType('kfp_local.cli')
    command.main = mock.Mock()
    package.cli = command
    return {'kfp_local': package, 'kfp_local.cli': command}


class TestLocal(unittest.TestCase):
    def invoke(self, *args: str) -> testing.Result:
        return testing.CliRunner().invoke(cli.cli, ['local', *args], obj={})

    def test_is_listed(self) -> None:
        result = testing.CliRunner().invoke(cli.cli, ['--help'], obj={})
        self.assertEqual(result.exit_code, 0)
        self.assertIn('local', result.output)
        self.assertIn('without Kubernetes', result.output)

    def test_forwards_everything_after_local(self) -> None:
        modules = _installed()
        with mock.patch.dict(sys.modules, modules):
            result = self.invoke('ui', '--no-browser', '--ui-port', '8080')
        self.assertEqual(result.exit_code, 0, result.output)
        modules['kfp_local.cli'].main.assert_called_once_with(
            ['ui', '--no-browser', '--ui-port', '8080'], prog_name='kfp local'
        )

    def test_help_is_answered_by_the_package(self) -> None:
        # Its commands and options are not known here.
        for arguments in (['--help'], ['ui', '--help'], []):
            modules = _installed()
            with mock.patch.dict(sys.modules, modules):
                result = self.invoke(*arguments)
            self.assertEqual(result.exit_code, 0, result.output)
            modules['kfp_local.cli'].main.assert_called_once_with(
                arguments, prog_name='kfp local'
            )

    def test_says_how_to_install_the_package(self) -> None:
        # None in sys.modules makes the import fail, as an absent package does.
        with mock.patch.dict(
            sys.modules, {'kfp_local': None, 'kfp_local.cli': None}
        ):
            result = self.invoke('ui')
        self.assertEqual(result.exit_code, 1)
        self.assertIn('pip install "kfp[local]"', result.output)
        # Users install the extra and never name the package behind it.
        self.assertNotIn('pip install kfp-local', result.output)
        self.assertNotIn('Traceback', result.output)

    def test_rejects_a_package_it_cannot_drive(self) -> None:
        modules = _installed(protocol=2, version='3.0.0')
        with mock.patch.dict(sys.modules, modules):
            result = self.invoke('ui')
        self.assertEqual(result.exit_code, 1)
        self.assertIn(
            'kfp-local 3.0.0 does not work with this version of kfp',
            result.output,
        )
        # As for a missing package: the extra installs the matching one.
        self.assertIn('pip install "kfp[local]"', result.output)
        modules['kfp_local.cli'].main.assert_not_called()

    def test_does_not_run_an_earlier_package_of_the_same_name(self) -> None:
        # The 1.x releases of kfp-local were an unrelated project for the v1
        # SDK. One that is still installed has no protocol to check, and its
        # command module is not imported to find out more.
        earlier = types.ModuleType('kfp_local')
        earlier.__version__ = '1.1.0'

        with mock.patch.dict(
            sys.modules, {'kfp_local': earlier, 'kfp_local.cli': None}
        ):
            result = self.invoke('ui')
        self.assertEqual(result.exit_code, 1)
        self.assertIn(
            'kfp-local 1.1.0 does not work with this version of kfp',
            result.output,
        )
        self.assertIn('pip install "kfp[local]"', result.output)
        self.assertNotIn('Traceback', result.output)

    def test_reports_a_package_that_fails_to_import(self) -> None:
        # Not an ImportError: the package is there, and breaks when loaded.
        with mock.patch(
            'importlib.import_module', side_effect=AttributeError('v1 only')
        ):
            result = self.invoke('ui')
        self.assertEqual(result.exit_code, 1)
        self.assertIn('does not work with this version of kfp', result.output)
        self.assertIn('pip install "kfp[local]"', result.output)
        self.assertNotIn('Traceback', result.output)


if __name__ == '__main__':
    unittest.main()
