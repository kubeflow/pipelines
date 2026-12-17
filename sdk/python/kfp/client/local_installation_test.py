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
"""Tests for kfp.client.local_installation, against a stand-in kfp-local."""

import sys
import types
import unittest
from typing import Dict, List, Optional
from unittest import mock

from kfp.client import local_installation


def running(
    api_endpoint: str = 'http://127.0.0.1:3002',
    ui_endpoint: Optional[str] = 'http://127.0.0.1:3000',
    data_dir: str = '/data/one',
    ready: bool = True,
) -> types.SimpleNamespace:
    """Returns an installation as kfp-local lists it."""
    return types.SimpleNamespace(
        api_endpoint=api_endpoint,
        ui_endpoint=ui_endpoint,
        data_dir=data_dir,
        ready=ready,
    )


def installed(
    installations: List[types.SimpleNamespace],
    protocol: int = 1,
    version: str = '9.9.9',
) -> Dict[str, types.ModuleType]:
    """Returns stand-ins for kfp-local with these installations running."""
    package = types.ModuleType('kfp_local')
    package.CLI_PROTOCOL = protocol
    package.__version__ = version
    instance = types.ModuleType('kfp_local.instance')
    instance.running_instances = mock.Mock(return_value=installations)
    package.instance = instance
    return {'kfp_local': package, 'kfp_local.instance': instance}


class TestEndpoints(unittest.TestCase):
    def test_of_the_installation_that_is_running(self) -> None:
        with mock.patch.dict(sys.modules, installed([running()])):
            self.assertEqual(
                local_installation.endpoints(),
                ('http://127.0.0.1:3002', 'http://127.0.0.1:3000'),
            )

    def test_of_an_installation_without_a_ui(self) -> None:
        # Started with "kfp local server".
        with mock.patch.dict(
            sys.modules, installed([running(ui_endpoint=None)])
        ):
            self.assertEqual(
                local_installation.endpoints(), ('http://127.0.0.1:3002', None)
            )

    def test_says_how_to_start_one_when_none_is_running(self) -> None:
        with mock.patch.dict(sys.modules, installed([])):
            with self.assertRaisesRegex(
                local_installation.LocalInstallationError,
                'No local installation is running.*kfp local ui',
            ):
                local_installation.endpoints()

    def test_does_not_hand_out_an_endpoint_nothing_answers_on_yet(
        self,
    ) -> None:
        with mock.patch.dict(sys.modules, installed([running(ready=False)])):
            with self.assertRaisesRegex(
                local_installation.LocalInstallationError,
                '/data/one is still starting',
            ):
                local_installation.endpoints()

    def test_does_not_choose_between_several(self) -> None:
        both = [
            running(),
            running(
                api_endpoint='http://127.0.0.1:4002',
                ui_endpoint=None,
                data_dir='/data/two',
            ),
        ]
        with mock.patch.dict(sys.modules, installed(both)):
            with self.assertRaises(
                local_installation.LocalInstallationError
            ) as raised:
                local_installation.endpoints()
        message = str(raised.exception)
        self.assertIn('2 local installations are running', message)
        # What to write in place of "local", for each of them.
        self.assertIn("host='http://127.0.0.1:3002'", message)
        self.assertIn('/data/one', message)
        self.assertIn("host='http://127.0.0.1:4002'", message)
        self.assertIn('/data/two', message)

    def test_says_how_to_install_the_package(self) -> None:
        # None in sys.modules makes the import fail, as an absent package does.
        with mock.patch.dict(
            sys.modules, {'kfp_local': None, 'kfp_local.instance': None}
        ):
            with self.assertRaisesRegex(
                local_installation.LocalInstallationError,
                r'pip install "kfp\[local\]"',
            ):
                local_installation.endpoints()

    def test_rejects_a_package_it_cannot_drive(self) -> None:
        modules = installed([running()], protocol=2, version='3.0.0')
        with mock.patch.dict(sys.modules, modules):
            with self.assertRaisesRegex(
                local_installation.LocalInstallationError,
                'kfp-local 3.0.0 does not work with this version of kfp',
            ):
                local_installation.endpoints()
        modules['kfp_local.instance'].running_instances.assert_not_called()

    def test_does_not_run_an_earlier_package_of_the_same_name(self) -> None:
        # The 1.x releases of kfp-local were an unrelated project. Its
        # modules are not imported to find out what is running.
        earlier = types.ModuleType('kfp_local')
        earlier.__version__ = '1.1.0'
        with mock.patch.dict(
            sys.modules, {'kfp_local': earlier, 'kfp_local.instance': None}
        ):
            with self.assertRaisesRegex(
                local_installation.LocalInstallationError,
                'kfp-local 1.1.0 does not work with this version of kfp',
            ):
                local_installation.endpoints()


if __name__ == '__main__':
    unittest.main()
