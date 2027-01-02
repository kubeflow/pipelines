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
import contextlib
import io
import os
import unittest
from typing import Optional
from unittest import mock

import docker

from kfp import dsl, local
from kfp.dsl import Artifact, Output
from kfp.dsl import constants as dsl_constants
from kfp.local import docker_task_handler, testing_utilities


class DockerMockTestCase(unittest.TestCase):
    def setUp(self):
        super().setUp()
        self.docker_mock = mock.Mock()
        patcher = mock.patch('docker.from_env')
        self.mocked_docker_client = patcher.start().return_value

        mock_container = mock.Mock()
        self.mocked_docker_client.containers.run.return_value = mock_container
        # mock successful run
        mock_container.logs.return_value = [
            'fake'.encode('utf-8'),
            'container'.encode('utf-8'),
            'logs'.encode('utf-8'),
        ]
        mock_container.wait.return_value = {'StatusCode': 0}

    def teardown(self):
        super().tearDown()
        self.docker_mock.reset_mock()


class TestRunDockerContainer(DockerMockTestCase):
    def test_no_volumes(self):
        docker_task_handler.run_docker_container(
            docker.from_env(),
            image='alpine',
            command=['echo', 'foo'],
            volumes={},
        )

        self.mocked_docker_client.containers.run.assert_called_once_with(
            image='alpine:latest',
            command=['echo', 'foo'],
            detach=True,
            stdout=True,
            stderr=True,
            volumes={},
            auto_remove=True,
        )

    def test_cwd_volume(self):
        current_test_dir = os.path.dirname(os.path.abspath(__file__))
        docker_task_handler.run_docker_container(
            client=docker.from_env(),
            image='alpine',
            command=['cat', '/localdir/docker_task_handler_test.py'],
            volumes={current_test_dir: {'bind': '/localdir', 'mode': 'ro'}},
        )
        self.mocked_docker_client.containers.run.assert_called_once_with(
            image='alpine:latest',
            command=['cat', '/localdir/docker_task_handler_test.py'],
            detach=True,
            stdout=True,
            stderr=True,
            volumes={current_test_dir: {'bind': '/localdir', 'mode': 'ro'}},
            auto_remove=True,
        )


class TestDockerTaskHandler(DockerMockTestCase):
    def test_get_volumes_to_mount(self):
        # Mock LocalExecutionConfig.instance to be None (no workspace configured)
        with mock.patch('kfp.local.config.LocalExecutionConfig.instance', None):
            handler = docker_task_handler.DockerTaskHandler(
                image='alpine',
                full_command=['echo', 'foo'],
                pipeline_root=os.path.abspath('my_root'),
                runner=local.DockerRunner(),
            )
            volumes = handler.get_volumes_to_mount()
            self.assertEqual(
                volumes,
                {
                    os.path.abspath('my_root'): {
                        'bind': os.path.abspath('my_root'),
                        'mode': 'rw',
                    }
                },
            )

    def test_get_volumes_to_mount_with_workspace(self):
        # Mock the LocalExecutionConfig to have a workspace_root
        with mock.patch(
            'kfp.local.config.LocalExecutionConfig.instance'
        ) as mock_instance:
            mock_instance.workspace_root = '/tmp/test-workspace'

            handler = docker_task_handler.DockerTaskHandler(
                image='alpine',
                full_command=['echo', 'foo'],
                pipeline_root=os.path.abspath('my_root'),
                runner=local.DockerRunner(),
            )
            volumes = handler.get_volumes_to_mount()

            expected_volumes = {
                os.path.abspath('my_root'): {
                    'bind': os.path.abspath('my_root'),
                    'mode': 'rw',
                },
                '/tmp/test-workspace': {
                    'bind': dsl_constants.WORKSPACE_MOUNT_PATH,
                    'mode': 'rw',
                },
            }
            self.assertEqual(volumes, expected_volumes)

    def test_get_volumes_to_mount_with_relative_workspace(self):
        # Mock the LocalExecutionConfig to have a relative workspace_root
        with mock.patch(
            'kfp.local.config.LocalExecutionConfig.instance'
        ) as mock_instance:
            mock_instance.workspace_root = 'test-workspace'

            handler = docker_task_handler.DockerTaskHandler(
                image='alpine',
                full_command=['echo', 'foo'],
                pipeline_root=os.path.abspath('my_root'),
                runner=local.DockerRunner(),
            )
            volumes = handler.get_volumes_to_mount()

            # The relative workspace path should be converted to absolute
            abs_workspace_path = os.path.abspath('test-workspace')
            expected_volumes = {
                os.path.abspath('my_root'): {
                    'bind': os.path.abspath('my_root'),
                    'mode': 'rw',
                },
                abs_workspace_path: {
                    'bind': dsl_constants.WORKSPACE_MOUNT_PATH,
                    'mode': 'rw',
                },
            }
            self.assertEqual(volumes, expected_volumes)

    def test_get_volumes_to_mount_with_selinux(self):
        # Mock LocalExecutionConfig.instance to have a workspace_root
        with mock.patch(
            'kfp.local.config.LocalExecutionConfig.instance'
        ) as mock_instance:
            mock_instance.workspace_root = '/tmp/test-workspace'

            # Create handler
            handler = docker_task_handler.DockerTaskHandler(
                image='alpine',
                full_command=['echo', 'foo'],
                pipeline_root=os.path.abspath('my_root'),
                runner=local.DockerRunner(),
            )

            # Mock docker client with SELinux option
            client = mock.Mock()
            client.info.return_value = {'SecurityOptions': ['name=selinux']}
            volumes = handler.get_volumes_to_mount(client)

            # Expect ",z" added to mode
            self.assertEqual(
                volumes[os.path.abspath('my_root')]['mode'], 'rw,z'
            )
            self.assertEqual(
                volumes['/tmp/test-workspace']['bind'],
                dsl_constants.WORKSPACE_MOUNT_PATH,
            )
            self.assertEqual(volumes['/tmp/test-workspace']['mode'], 'rw,z')

    def test_get_volumes_to_mount_without_workspace(self):
        # Mock the LocalExecutionConfig to have no workspace_root
        with mock.patch(
            'kfp.local.config.LocalExecutionConfig.instance'
        ) as mock_instance:
            mock_instance.workspace_root = None

            handler = docker_task_handler.DockerTaskHandler(
                image='alpine',
                full_command=['echo', 'foo'],
                pipeline_root=os.path.abspath('my_root'),
                runner=local.DockerRunner(),
            )
            volumes = handler.get_volumes_to_mount()

            expected_volumes = {
                os.path.abspath('my_root'): {
                    'bind': os.path.abspath('my_root'),
                    'mode': 'rw',
                }
            }
            self.assertEqual(volumes, expected_volumes)

    def test_get_volumes_to_mount_with_empty_workspace_root(self):
        previous_instance = local.config.LocalExecutionConfig.instance
        self.addCleanup(
            setattr,
            local.config.LocalExecutionConfig,
            'instance',
            previous_instance,
        )
        runner = local.DockerRunner()
        pipeline_root = os.path.abspath('local_outputs')
        local.init(
            runner=runner,
            pipeline_root=pipeline_root,
            workspace_root='',
        )
        handler = docker_task_handler.DockerTaskHandler(
            image='example',
            full_command=[],
            pipeline_root=pipeline_root,
            runner=runner,
        )
        volumes = handler.get_volumes_to_mount()

        self.assertNotIn(os.getcwd(), volumes)
        self.assertEqual(
            volumes,
            {
                pipeline_root: {
                    'bind': pipeline_root,
                    'mode': 'rw',
                }
            },
        )

    def test_run(self):
        # Mock LocalExecutionConfig.instance to be None (no workspace configured)
        with mock.patch('kfp.local.config.LocalExecutionConfig.instance', None):
            handler = docker_task_handler.DockerTaskHandler(
                image='alpine',
                full_command=['echo', 'foo'],
                pipeline_root=os.path.abspath('my_root'),
                runner=local.DockerRunner(),
            )

            handler.run()
            self.mocked_docker_client.containers.run.assert_called_once_with(
                image='alpine:latest',
                command=['echo', 'foo'],
                detach=True,
                stdout=True,
                stderr=True,
                volumes={
                    os.path.abspath('my_root'): {
                        'bind': os.path.abspath('my_root'),
                        'mode': 'rw',
                    }
                },
                auto_remove=True,
            )

    def test_run_passes_env_vars(self):
        """Env vars supplied to the handler are forwarded to containers.run as
        `environment=`."""
        with mock.patch('kfp.local.config.LocalExecutionConfig.instance', None):
            handler = docker_task_handler.DockerTaskHandler(
                image='alpine',
                full_command=['echo', 'foo'],
                pipeline_root=os.path.abspath('my_root'),
                runner=local.DockerRunner(),
                env_vars={'FOO': 'bar', 'BAZ': 'qux'},
            )
            handler.run()
            kwargs = self.mocked_docker_client.containers.run.call_args[1]
            self.assertEqual(
                kwargs.get('environment'),
                {
                    'FOO': 'bar',
                    'BAZ': 'qux',
                },
            )

    def test_run_no_env_vars_omits_environment(self):
        """With no env vars and no user-supplied `environment` in
        container_run_args, `environment` is not passed to containers.run."""
        with mock.patch('kfp.local.config.LocalExecutionConfig.instance', None):
            handler = docker_task_handler.DockerTaskHandler(
                image='alpine',
                full_command=['echo', 'foo'],
                pipeline_root=os.path.abspath('my_root'),
                runner=local.DockerRunner(),
            )
            handler.run()
            kwargs = self.mocked_docker_client.containers.run.call_args[1]
            self.assertNotIn('environment', kwargs)

    def test_run_passes_runner_environment_without_merging(self):
        """DockerTaskHandler forwards preconfigured runner environment as-is.

        Env precedence is decided by task_dispatcher before handler
        creation.
        """
        with mock.patch('kfp.local.config.LocalExecutionConfig.instance', None):
            handler = docker_task_handler.DockerTaskHandler(
                image='alpine',
                full_command=['echo', 'foo'],
                pipeline_root=os.path.abspath('my_root'),
                runner=local.DockerRunner(environment={'FOO': 'user-override'}),
            )
            handler.run()
            kwargs = self.mocked_docker_client.containers.run.call_args[1]
            self.assertEqual(
                kwargs.get('environment'),
                {
                    'FOO': 'user-override',
                },
            )

    def test_pipeline_root_relpath(self):
        # Mock LocalExecutionConfig.instance to be None (no workspace configured)
        with mock.patch('kfp.local.config.LocalExecutionConfig.instance', None):
            with self.assertRaisesRegex(
                ValueError,
                r"'pipeline_root' should be an absolute path to correctly construct the volume mount specification\.",
            ):
                docker_task_handler.DockerTaskHandler(
                    image='alpine',
                    full_command=['echo', 'foo'],
                    pipeline_root='my_relpath',
                    runner=local.DockerRunner(),
                ).run()


class TestAddLatestTagIfNotPresent(unittest.TestCase):
    def test_no_tag(self):
        actual = docker_task_handler.add_latest_tag_if_not_present(
            image='alpine'
        )
        expected = 'alpine:latest'
        self.assertEqual(actual, expected)

    def test_latest_tag(self):
        actual = docker_task_handler.add_latest_tag_if_not_present(
            image='alpine:latest'
        )
        expected = 'alpine:latest'
        self.assertEqual(actual, expected)

    def test_no_tag(self):
        actual = docker_task_handler.add_latest_tag_if_not_present(
            image='alpine:3.19.0'
        )
        expected = 'alpine:3.19.0'
        self.assertEqual(actual, expected)


class TestRunDockerContainer(unittest.TestCase):
    def _make_client(self, log_chunks, status_code=0):
        client = mock.MagicMock()
        image = mock.MagicMock()
        image.tags = ['alpine:latest']
        image.attrs = {'RepoDigests': []}
        client.images.list.return_value = [image]

        container = client.containers.run.return_value
        container.logs.return_value = log_chunks
        container.wait.return_value = {'StatusCode': status_code}
        return client

    def test_non_utf8_log_bytes_are_replaced_and_exit_code_returned(self):
        client = self._make_client([b'progress: \xff\n'], status_code=0)
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            exit_code = docker_task_handler.run_docker_container(
                client=client,
                image='alpine:latest',
                command=['true'],
                volumes={},
            )
        self.assertEqual(exit_code, 0)
        self.assertIn('progress: \ufffd\n', buf.getvalue())

    def test_non_utf8_log_bytes_preserve_nonzero_exit_code(self):
        client = self._make_client([b'error: \xfe\xff\n'], status_code=2)
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            exit_code = docker_task_handler.run_docker_container(
                client=client,
                image='alpine:latest',
                command=['false'],
                volumes={},
            )
        self.assertEqual(exit_code, 2)
        self.assertIn('error: \ufffd\ufffd\n', buf.getvalue())

    def test_split_multibyte_utf8_and_truncated_eof_sequence(self):
        client = self._make_client(
            [b'done \xe2\x9c', b'\x93\n', b'trunc \xe2\x9c'], status_code=0
        )
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            exit_code = docker_task_handler.run_docker_container(
                client=client,
                image='alpine:latest',
                command=['true'],
                volumes={},
            )
        self.assertEqual(exit_code, 0)
        self.assertIn('done \u2713\ntrunc \ufffd', buf.getvalue())


class TestE2E(
    DockerMockTestCase, testing_utilities.LocalRunnerEnvironmentTestCase
):
    def setUp(self):
        super().setUp()
        local.init(runner=local.DockerRunner())

    def test_python(self):

        @dsl.component
        def artifact_maker(x: str, a: Output[Artifact]):
            with open(a.path, 'w') as f:
                f.write(x)

        try:
            artifact_maker(x='foo')
        # cannot get outputs if they aren't created due to mock
        except FileNotFoundError:
            pass

        run_mock = self.mocked_docker_client.containers.run
        run_mock.assert_called_once()
        kwargs = run_mock.call_args[1]
        self.assertEqual(
            kwargs['image'],
            'python:3.11',
        )
        self.assertTrue(
            any('def artifact_maker' in c for c in kwargs['command'])
        )
        self.assertTrue(kwargs['detach'])
        self.assertTrue(kwargs['stdout'])
        self.assertTrue(kwargs['stderr'])
        root_vol_key = [
            key for key in kwargs['volumes'].keys() if 'local_outputs' in key
        ][0]
        self.assertEqual(kwargs['volumes'][root_vol_key]['bind'], root_vol_key)
        self.assertEqual(kwargs['volumes'][root_vol_key]['mode'], 'rw')

    def test_empty_container_component(self):

        @dsl.container_component
        def comp():
            return dsl.ContainerSpec(image='alpine')

        try:
            comp()
        # cannot get outputs if they aren't created due to mock
        except FileNotFoundError:
            pass

        run_mock = self.mocked_docker_client.containers.run
        run_mock.assert_called_once()
        kwargs = run_mock.call_args[1]
        self.assertEqual(
            kwargs['image'],
            'alpine:latest',
        )
        self.assertEqual(kwargs['command'], [])

    def test_container_component(self):

        @dsl.container_component
        def artifact_maker(
            x: str,
        ):
            return dsl.ContainerSpec(
                image='alpine',
                command=['sh', '-c', f'echo prefix-{x}'],
            )

        try:
            artifact_maker(x='foo')
        # cannot get outputs if they aren't created due to mock
        except FileNotFoundError:
            pass

        run_mock = self.mocked_docker_client.containers.run
        run_mock.assert_called_once()
        kwargs = run_mock.call_args[1]
        self.assertEqual(
            kwargs['image'],
            'alpine:latest',
        )
        self.assertEqual(
            kwargs['command'],
            [
                'sh',
                '-c',
                'echo prefix-foo',
            ],
        )
        self.assertTrue(kwargs['detach'])
        self.assertTrue(kwargs['stdout'])
        self.assertTrue(kwargs['stderr'])
        root_vol_key = [
            key for key in kwargs['volumes'].keys() if 'local_outputs' in key
        ][0]
        self.assertEqual(kwargs['volumes'][root_vol_key]['bind'], root_vol_key)
        self.assertEqual(kwargs['volumes'][root_vol_key]['mode'], 'rw')

    def test_if_present_with_string_omitted(self):

        @dsl.container_component
        def comp(x: Optional[str] = None):
            return dsl.ContainerSpec(
                image='alpine:3.19.0',
                command=[
                    dsl.IfPresentPlaceholder(
                        input_name='x',
                        then=['echo', x],
                        else_=['echo', 'No input provided!'],
                    )
                ],
            )

        comp()

        run_mock = self.mocked_docker_client.containers.run
        run_mock.assert_called_once()
        kwargs = run_mock.call_args[1]
        self.assertEqual(
            kwargs['image'],
            'alpine:3.19.0',
        )
        self.assertEqual(
            kwargs['command'],
            [
                'echo',
                'No input provided!',
            ],
        )

    def test_if_present_with_string_provided(self):

        @dsl.container_component
        def comp(x: Optional[str] = None):
            return dsl.ContainerSpec(
                image='alpine:3.19.0',
                command=[
                    dsl.IfPresentPlaceholder(
                        input_name='x',
                        then=['echo', x],
                        else_=['echo', 'No artifact provided!'],
                    )
                ],
            )

        comp(x='foo')

        run_mock = self.mocked_docker_client.containers.run
        run_mock.assert_called_once()
        kwargs = run_mock.call_args[1]
        self.assertEqual(
            kwargs['image'],
            'alpine:3.19.0',
        )
        self.assertEqual(
            kwargs['command'],
            [
                'echo',
                'foo',
            ],
        )

    def test_if_present_single_element_with_string_omitted(self):

        @dsl.container_component
        def comp(x: Optional[str] = None):
            return dsl.ContainerSpec(
                image='alpine:3.19.0',
                command=[
                    'echo',
                    dsl.IfPresentPlaceholder(
                        input_name='x',
                        then=x,
                        else_='No artifact provided!',
                    ),
                ],
            )

        comp()

        run_mock = self.mocked_docker_client.containers.run
        run_mock.assert_called_once()
        kwargs = run_mock.call_args[1]
        self.assertEqual(
            kwargs['image'],
            'alpine:3.19.0',
        )
        self.assertEqual(
            kwargs['command'],
            [
                'echo',
                'No artifact provided!',
            ],
        )

    def test_if_present_single_element_with_string_provided(self):

        @dsl.container_component
        def comp(x: Optional[str] = None):
            return dsl.ContainerSpec(
                image='alpine:3.19.0',
                command=[
                    'echo',
                    dsl.IfPresentPlaceholder(
                        input_name='x',
                        then=x,
                        else_='No artifact provided!',
                    ),
                ],
            )

        comp(x='foo')

        run_mock = self.mocked_docker_client.containers.run
        run_mock.assert_called_once()
        kwargs = run_mock.call_args[1]
        self.assertEqual(
            kwargs['image'],
            'alpine:3.19.0',
        )
        self.assertEqual(
            kwargs['command'],
            [
                'echo',
                'foo',
            ],
        )

    def test_concat_placeholder(self):

        @dsl.container_component
        def comp(x: Optional[str] = None):
            return dsl.ContainerSpec(
                image='alpine',
                command=[dsl.ConcatPlaceholder(['prefix-', x, '-suffix'])],
            )

        comp()

        run_mock = self.mocked_docker_client.containers.run
        run_mock.assert_called_once()
        kwargs = run_mock.call_args[1]
        self.assertEqual(
            kwargs['image'],
            'alpine:latest',
        )
        self.assertEqual(kwargs['command'], ['prefix-null-suffix'])

    def test_nested_concat_placeholder(self):

        @dsl.container_component
        def comp(x: Optional[str] = None):
            return dsl.ContainerSpec(
                image='alpine',
                command=[
                    'echo',
                    dsl.ConcatPlaceholder(
                        ['a', dsl.ConcatPlaceholder(['b', x, 'd'])]
                    ),
                ],
            )

        comp(x='c')

        run_mock = self.mocked_docker_client.containers.run
        run_mock.assert_called_once()
        kwargs = run_mock.call_args[1]
        self.assertEqual(
            kwargs['image'],
            'alpine:latest',
        )
        self.assertEqual(kwargs['command'], ['echo', 'abcd'])

    def test_ifpresent_in_concat_provided(self):

        @dsl.container_component
        def comp(x: Optional[str] = None):
            return dsl.ContainerSpec(
                image='alpine',
                command=[
                    'echo',
                    dsl.ConcatPlaceholder(
                        [
                            'there ',
                            dsl.ConcatPlaceholder(
                                [
                                    'is ',
                                    dsl.IfPresentPlaceholder(
                                        input_name='x',
                                        then='one thing',
                                        else_='another thing',
                                    ),
                                ]
                            ),
                        ]
                    ),
                ],
            )

        comp(x='c')

        run_mock = self.mocked_docker_client.containers.run
        run_mock.assert_called_once()
        kwargs = run_mock.call_args[1]
        self.assertEqual(
            kwargs['image'],
            'alpine:latest',
        )
        self.assertEqual(kwargs['command'], ['echo', 'there is one thing'])

    def test_ifpresent_in_concat_omitted(self):

        @dsl.container_component
        def comp(x: Optional[str] = None):
            return dsl.ContainerSpec(
                image='alpine',
                command=[
                    'echo',
                    dsl.ConcatPlaceholder(
                        [
                            'there ',
                            dsl.ConcatPlaceholder(
                                [
                                    'is ',
                                    dsl.IfPresentPlaceholder(
                                        input_name='x',
                                        then='one thing',
                                        else_='another thing',
                                    ),
                                ]
                            ),
                        ]
                    ),
                ],
            )

        comp()

        run_mock = self.mocked_docker_client.containers.run
        run_mock.assert_called_once()
        kwargs = run_mock.call_args[1]
        self.assertEqual(
            kwargs['image'],
            'alpine:latest',
        )
        self.assertEqual(kwargs['command'], ['echo', 'there is another thing'])

    def test_concat_in_ifpresent_provided(self):

        @dsl.container_component
        def comp(x: Optional[str] = None):
            return dsl.ContainerSpec(
                image='alpine',
                command=[
                    'echo',
                    dsl.IfPresentPlaceholder(
                        input_name='x',
                        then=dsl.ConcatPlaceholder([x]),
                        else_=dsl.ConcatPlaceholder(['something', ' ', 'else']),
                    ),
                ],
            )

        comp(x='something')

        run_mock = self.mocked_docker_client.containers.run
        run_mock.assert_called_once()
        kwargs = run_mock.call_args[1]
        self.assertEqual(
            kwargs['image'],
            'alpine:latest',
        )
        self.assertEqual(kwargs['command'], ['echo', 'something'])

    def test_concat_in_ifpresent_omitted(self):

        @dsl.container_component
        def comp(x: Optional[str] = None):
            return dsl.ContainerSpec(
                image='alpine',
                command=[
                    'echo',
                    dsl.IfPresentPlaceholder(
                        input_name='x',
                        then=dsl.ConcatPlaceholder([x]),
                        else_=dsl.ConcatPlaceholder(['another', ' ', 'thing']),
                    ),
                ],
            )

        comp()

        run_mock = self.mocked_docker_client.containers.run
        run_mock.assert_called_once()
        kwargs = run_mock.call_args[1]
        self.assertEqual(
            kwargs['image'],
            'alpine:latest',
        )
        self.assertEqual(kwargs['command'], ['echo', 'another thing'])


if __name__ == '__main__':
    unittest.main()
