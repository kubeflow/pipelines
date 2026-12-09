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
from unittest import mock

from click import testing

from kfp.cli import cli


def _installed(protocol=1, version='9.9.9'):
    """Returns stand-ins for the kfp-local package and its command module."""
    package = types.ModuleType('kfp_local')
    package.CLI_PROTOCOL = protocol
    package.__version__ = version
    command = types.ModuleType('kfp_local.cli')
    command.main = mock.Mock()
    package.cli = command
    return {'kfp_local': package, 'kfp_local.cli': command}


class TestLocal(unittest.TestCase):
    def invoke(self, *args):
        return testing.CliRunner().invoke(cli.cli, ['local', *args], obj={})

    def test_is_listed(self):
        result = testing.CliRunner().invoke(cli.cli, ['--help'], obj={})
        self.assertEqual(result.exit_code, 0)
        self.assertIn('local', result.output)
        self.assertIn('without Kubernetes', result.output)

    def test_forwards_everything_after_local(self):
        modules = _installed()
        with mock.patch.dict(sys.modules, modules):
            result = self.invoke('ui', '--no-browser', '--ui-port', '8080')
        self.assertEqual(result.exit_code, 0, result.output)
        modules['kfp_local.cli'].main.assert_called_once_with(
            ['ui', '--no-browser', '--ui-port', '8080'], prog_name='kfp local'
        )

    def test_help_is_answered_by_the_package(self):
        # Its commands and options are not known here.
        for arguments in (['--help'], ['ui', '--help'], []):
            modules = _installed()
            with mock.patch.dict(sys.modules, modules):
                result = self.invoke(*arguments)
            self.assertEqual(result.exit_code, 0, result.output)
            modules['kfp_local.cli'].main.assert_called_once_with(
                arguments, prog_name='kfp local'
            )

    def test_says_how_to_install_the_package(self):
        # None in sys.modules makes the import fail, as an absent package does.
        with mock.patch.dict(
            sys.modules, {'kfp_local': None, 'kfp_local.cli': None}
        ):
            result = self.invoke('ui')
        self.assertEqual(result.exit_code, 1)
        self.assertIn('python local/build.py', result.output)
        self.assertIn(
            'pip install local/dist/kfp_local-*.whl ./sdk/python',
            result.output,
        )
        # The project of that name on PyPI is not this package.
        self.assertNotIn('pip install kfp-local', result.output)
        self.assertIn('Do not install "kfp-local" from PyPI', result.output)
        self.assertNotIn('Traceback', result.output)

    def test_rejects_a_package_it_cannot_drive(self):
        modules = _installed(protocol=2, version='3.0.0')
        with mock.patch.dict(sys.modules, modules):
            result = self.invoke('ui')
        self.assertEqual(result.exit_code, 1)
        self.assertIn(
            'kfp-local 3.0.0 does not work with this version of kfp',
            result.output,
        )
        # As for a missing package: both from one checkout, and not the
        # project of that name on PyPI.
        self.assertIn(
            'pip install local/dist/kfp_local-*.whl ./sdk/python',
            result.output,
        )
        self.assertNotIn('kfp kfp-local', result.output)
        self.assertIn('Do not install "kfp-local" from PyPI', result.output)
        modules['kfp_local.cli'].main.assert_not_called()


if __name__ == '__main__':
    unittest.main()
