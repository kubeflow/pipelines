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
"""Tests for config.py."""

import os
import unittest
from unittest import mock

from kfp import local
from kfp.local import config
from kfp.local.pip_install_manager import pip_install_manager


class LocalRunnerConfigTest(unittest.TestCase):
    def setUp(self):
        config.LocalExecutionConfig.instance = None

    def test_local_runner_config_init(self):
        """Test instance attributes with one constructor call."""
        config.LocalExecutionConfig(
            pipeline_root='my/local/root',
            workspace_root='/tmp/test-workspace',
            runner=local.SubprocessRunner(use_venv=True),
            raise_on_error=True,
        )

        instance = config.LocalExecutionConfig.instance

        self.assertEqual(instance.pipeline_root, 'my/local/root')
        self.assertEqual(instance.workspace_root, '/tmp/test-workspace')
        self.assertEqual(instance.runner, local.SubprocessRunner(use_venv=True))
        self.assertIs(instance.raise_on_error, True)

    def test_local_runner_config_is_singleton(self):
        """Test instance attributes with multiple constructor calls."""
        config.LocalExecutionConfig(
            pipeline_root='my/local/root',
            workspace_root='/tmp/test-workspace-1',
            runner=local.SubprocessRunner(),
            raise_on_error=True,
        )
        config.LocalExecutionConfig(
            pipeline_root='other/local/root',
            workspace_root='/tmp/test-workspace-2',
            runner=local.SubprocessRunner(use_venv=False),
            raise_on_error=False,
        )

        instance = config.LocalExecutionConfig.instance

        self.assertEqual(instance.pipeline_root, 'other/local/root')
        self.assertEqual(instance.workspace_root, '/tmp/test-workspace-2')
        self.assertEqual(
            instance.runner, local.SubprocessRunner(use_venv=False)
        )
        self.assertFalse(instance.raise_on_error, False)

    def test_validate_success(self):
        config.LocalExecutionConfig(
            pipeline_root='other/local/root',
            workspace_root='/tmp/test-workspace',
            runner=local.SubprocessRunner(use_venv=False),
            raise_on_error=False,
        )
        config.LocalExecutionConfig.validate()

    def test_validate_fail(self):
        with self.assertRaisesRegex(
            RuntimeError,
            r"Local environment not initialized. Please run 'kfp\.local\.init\(\)' before executing tasks locally\.",
        ):
            config.LocalExecutionConfig.validate()


class TestInitCalls(unittest.TestCase):
    def setUp(self):
        config.LocalExecutionConfig.instance = None

    def test_init_more_than_once(self):
        """Tests config instance attributes with one init() call."""
        local.init(
            pipeline_root='my/local/root',
            runner=local.SubprocessRunner(use_venv=True),
        )

        instance = config.LocalExecutionConfig.instance

        self.assertEqual(instance.pipeline_root, 'my/local/root')
        self.assertEqual(instance.runner, local.SubprocessRunner(use_venv=True))

    def test_init_more_than_once(self):
        """Test config instance attributes with multiple init() calls."""
        local.init(
            pipeline_root='my/local/root',
            runner=local.SubprocessRunner(),
        )
        local.init(
            pipeline_root='other/local/root',
            runner=local.SubprocessRunner(use_venv=False),
            raise_on_error=False,
        )

        instance = config.LocalExecutionConfig.instance

        self.assertEqual(
            instance.pipeline_root, os.path.abspath('other/local/root')
        )
        self.assertEqual(
            instance.runner, local.SubprocessRunner(use_venv=False)
        )
        self.assertFalse(instance.raise_on_error, False)

    def test_runner_validation(self):
        """Test config instance attributes with multiple init() calls."""
        with self.assertRaisesRegex(
            ValueError,
            r'Got unknown runner foo of type str\. Runner should be one of the following types: SubprocessRunner\.',
        ):
            local.init(runner='foo')

    @mock.patch('kfp.local.pip_install_manager.pip_install_manager.configure')
    def test_subprocess_runner_configures_pip_manager_without_venv(
        self, mock_configure
    ):
        local.SubprocessRunner(
            use_venv=False,
            serialize_pip_installs=True,
            max_concurrent_pip_installs=1,
        )

        mock_configure.assert_called_once_with(
            serialize_installs=True, max_concurrent=1
        )


class TestDockerRunner(unittest.TestCase):
    def test_import_error(self):
        with mock.patch.dict('sys.modules', {'docker': None}):
            with self.assertRaisesRegex(
                ImportError,
                r"Package 'docker' must be installed to use 'DockerRunner'\. Install it using 'pip install docker'\.",
            ):
                local.DockerRunner()

    def test_good_container_args(self):
        local.DockerRunner(network_mode='none')

    def test_unknown_container_args(self):
        with self.assertRaisesRegex(
            ValueError,
            r'Unsupported `docker run` arguments, see Package `docker` for details: .*',
        ):
            local.DockerRunner(image='spaghetti', favorite_vegetable='zucchini')

    def test_excess_container_args(self):
        with self.assertRaisesRegex(
            ValueError,
            r'The following docker run arguments should not be specified: .*',
        ):
            local.DockerRunner(image='spaghetti')


_INVALID_MAX_CONCURRENT_VALUES = (0, -1, -5, True, False, 1.5, 2.0, '2', None)


def _assert_semaphore_capacity(
    test_case: unittest.TestCase, semaphore, expected_limit: int
):
    acquired = 0
    try:
        for _ in range(expected_limit):
            test_case.assertTrue(semaphore.acquire(blocking=False))
            acquired += 1
        extra = semaphore.acquire(blocking=False)
        if extra:
            semaphore.release()
        test_case.assertFalse(extra)
    finally:
        for _ in range(acquired):
            semaphore.release()


class TestRunnerPipInstallValidation(unittest.TestCase):
    def setUp(self):
        self._saved_manager_state = (
            pip_install_manager._serialize_installs,
            pip_install_manager._max_concurrent,
            pip_install_manager._pip_install_semaphore,
            pip_install_manager._docker_max_concurrent,
            pip_install_manager._docker_install_semaphore,
        )
        self._saved_config_instance = config.LocalExecutionConfig.instance

    def tearDown(self):
        (
            pip_install_manager._serialize_installs,
            pip_install_manager._max_concurrent,
            pip_install_manager._pip_install_semaphore,
            pip_install_manager._docker_max_concurrent,
            pip_install_manager._docker_install_semaphore,
        ) = self._saved_manager_state
        config.LocalExecutionConfig.instance = self._saved_config_instance

    def test_subprocess_runner_rejects_invalid_max_concurrent(self):
        for serialize in (False, True):
            for value in _INVALID_MAX_CONCURRENT_VALUES:
                with self.subTest(
                    serialize_pip_installs=serialize, value=value
                ):
                    with self.assertRaisesRegex(
                        ValueError, 'max_concurrent_pip_installs'
                    ):
                        local.SubprocessRunner(
                            use_venv=False,
                            serialize_pip_installs=serialize,
                            max_concurrent_pip_installs=value,
                        )

    def test_docker_runner_rejects_invalid_max_concurrent(self):
        for value in _INVALID_MAX_CONCURRENT_VALUES:
            with self.subTest(value=value):
                with self.assertRaisesRegex(
                    ValueError, 'max_concurrent_pip_installs'
                ):
                    local.DockerRunner(max_concurrent_pip_installs=value)

    def test_subprocess_runner_accepts_valid_positive_max_concurrent(self):
        for limit in (1, 3, 4):
            with self.subTest(max_concurrent_pip_installs=limit):
                local.SubprocessRunner(
                    use_venv=False,
                    serialize_pip_installs=False,
                    max_concurrent_pip_installs=limit,
                )
                self.assertFalse(pip_install_manager.is_serialized())
                self.assertEqual(pip_install_manager._max_concurrent, limit)
                _assert_semaphore_capacity(
                    self,
                    pip_install_manager.get_install_semaphore(),
                    limit,
                )

        local.SubprocessRunner(
            use_venv=False,
            serialize_pip_installs=True,
            max_concurrent_pip_installs=3,
        )
        self.assertTrue(pip_install_manager.is_serialized())
        _assert_semaphore_capacity(
            self, pip_install_manager.get_install_semaphore(), 1
        )

    def test_docker_runner_accepts_valid_positive_max_concurrent(self):
        for limit in (1, 3, 4):
            with self.subTest(max_concurrent_pip_installs=limit):
                local.DockerRunner(max_concurrent_pip_installs=limit)
                self.assertEqual(
                    pip_install_manager._docker_max_concurrent, limit
                )
                _assert_semaphore_capacity(
                    self,
                    pip_install_manager.get_docker_semaphore(),
                    limit,
                )

    def test_subprocess_runner_invalid_value_preserves_previous_limit(self):
        local.SubprocessRunner(
            use_venv=False,
            serialize_pip_installs=False,
            max_concurrent_pip_installs=3,
        )
        semaphore = pip_install_manager.get_install_semaphore()

        for serialize in (True, False):
            for value in _INVALID_MAX_CONCURRENT_VALUES:
                with self.subTest(
                    serialize_pip_installs=serialize, value=value
                ):
                    with self.assertRaisesRegex(
                        ValueError, 'max_concurrent_pip_installs'
                    ):
                        local.SubprocessRunner(
                            use_venv=False,
                            serialize_pip_installs=serialize,
                            max_concurrent_pip_installs=value,
                        )
                    self.assertFalse(pip_install_manager.is_serialized())
                    self.assertIs(
                        pip_install_manager.get_install_semaphore(), semaphore
                    )
                    self.assertEqual(pip_install_manager._max_concurrent, 3)
                    _assert_semaphore_capacity(self, semaphore, 3)

    def test_docker_runner_invalid_value_preserves_previous_limit(self):
        local.DockerRunner(max_concurrent_pip_installs=3)
        semaphore = pip_install_manager.get_docker_semaphore()

        for value in _INVALID_MAX_CONCURRENT_VALUES:
            with self.subTest(value=value):
                with self.assertRaisesRegex(
                    ValueError, 'max_concurrent_pip_installs'
                ):
                    local.DockerRunner(max_concurrent_pip_installs=value)
                self.assertIs(
                    pip_install_manager.get_docker_semaphore(), semaphore
                )
                self.assertEqual(pip_install_manager._docker_max_concurrent, 3)
                _assert_semaphore_capacity(self, semaphore, 3)


if __name__ == '__main__':
    unittest.main()
