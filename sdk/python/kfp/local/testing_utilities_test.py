# Copyright 2023 The Kubeflow Authors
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
"""Tests for local runner test fixtures."""

import pathlib
import unittest
from unittest import mock

from kfp import dsl
from kfp.local import docker_task_handler
from kfp.local import testing_utilities


class TestLocalPipelineSpecSetup(unittest.TestCase):

    def test_failed_spec_copy_cleans_up_worker(self):
        original_dir = pathlib.Path.cwd()
        original_component = dsl.component
        handler = docker_task_handler.DockerTaskHandler
        original_volumes = handler.get_volumes_to_mount

        class FixtureCase(testing_utilities.LocalPipelineSpecTestCase):

            def runTest(self):
                self.fail('setup should fail before the test runs')

        case = FixtureCase()
        result = unittest.TestResult()

        with mock.patch.object(
                testing_utilities.shutil,
                'copytree',
                side_effect=[None, OSError('spec copy failed')]):
            case.run(result)

        self.assertEqual(len(result.errors), 1)
        self.assertIn('spec copy failed', result.errors[0][1])
        self.assertEqual(pathlib.Path.cwd(), original_dir)
        self.assertIs(dsl.component, original_component)
        self.assertIs(handler.get_volumes_to_mount, original_volumes)
        self.assertFalse(pathlib.Path(case.isolated_kfp_dir).exists())
        self.assertFalse(pathlib.Path(case.temp_dir.name).exists())
