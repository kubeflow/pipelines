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
"""Task cache regressions with real cache storage and stubbed task dispatch."""

import tempfile
from unittest import mock

from absl.testing import parameterized

from kfp import local
from kfp.local import cache, io, status, task_dispatcher
from kfp.local.orchestrator import task_executor
from kfp.pipeline_spec import pipeline_spec_pb2


class RunnerEnvironmentCacheTest(parameterized.TestCase):
    def setUp(self):
        super().setUp()
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.pipeline_root = directory.name
        cache_patch = mock.patch.object(
            cache,
            'get_local_cache',
            return_value=cache.LocalCache(directory.name),
        )
        self.get_cache = cache_patch.start()
        self.addCleanup(cache_patch.stop)
        dispatch_patch = mock.patch.object(
            task_dispatcher,
            'run_single_task_implementation',
            return_value=({'Output': 'result'}, status.Status.SUCCESS),
        )
        self.dispatch = dispatch_patch.start()
        self.addCleanup(dispatch_patch.stop)
        self.task_spec = pipeline_spec_pb2.PipelineTaskSpec()
        self.task_spec.component_ref.name = 'comp-read-env'
        self.task_spec.caching_options.enable_cache = True
        self.component_spec = pipeline_spec_pb2.ComponentSpec(
            executor_label='exec-read-env'
        )
        self.executor_spec = (
            pipeline_spec_pb2.PipelineDeploymentConfig.ExecutorSpec()
        )
        self.container = self.executor_spec.container
        self.container.image = 'python:3.11-slim'
        self.container.command.extend(['python3', '-c', 'print("example")'])

    def execute(self, runner):
        outputs, task_status = task_executor.execute_single_task(
            task_name='read-env',
            task_spec=self.task_spec,
            pipeline_resource_name='pipeline',
            components={'comp-read-env': self.component_spec},
            executors={'exec-read-env': self.executor_spec},
            io_store=io.IOStore(),
            pipeline_root=self.pipeline_root,
            runner=runner,
            unique_pipeline_id='run',
            fail_stack=[],
        )
        self.assertEqual(task_status, status.Status.SUCCESS)
        return outputs

    @parameterized.named_parameters(
        ('dict', lambda value: {'MODEL_REGION': value}),
        ('list', lambda value: [f'MODEL_REGION={value}']),
        ('tuple', lambda value: (f'MODEL_REGION={value}',)),
        ('pairs', lambda value: [('MODEL_REGION', value)]),
    )
    def test_changed_runner_environment_invalidates_cache(self, environment):
        self.dispatch.side_effect = [
            ({'Output': 'eu'}, status.Status.SUCCESS),
            ({'Output': 'us'}, status.Status.SUCCESS),
        ]
        outputs = [
            self.execute(local.DockerRunner(environment=environment(region)))
            for region in ['eu', 'eu', 'us']
        ]
        self.assertEqual(
            outputs, [{'Output': 'eu'}, {'Output': 'eu'}, {'Output': 'us'}]
        )
        self.assertEqual(self.dispatch.call_count, 2)

    def test_overridden_component_change_reuses_cache(self):
        region = self.container.env.add(name='MODEL_REGION', value='eu')
        runner = local.DockerRunner(environment={'MODEL_REGION': 'fixed'})
        self.execute(runner)
        region.value = 'us'
        self.execute(runner)
        self.dispatch.assert_called_once()

    def test_other_component_environment_changes_invalidate_cache(self):
        self.container.env.add(name='MODEL_REGION', value='base')
        mode = self.container.env.add(name='MODE', value='train')
        runner = local.DockerRunner(environment={'MODEL_REGION': 'fixed'})
        self.execute(runner)
        mode.value = 'eval'
        self.execute(runner)
        self.assertEqual(self.dispatch.call_count, 2)

    @parameterized.named_parameters(
        ('docker', local.DockerRunner),
        ('subprocess', lambda: local.SubprocessRunner(use_venv=False)),
    )
    def test_component_environment_changes_invalidate_cache(self, make_runner):
        region = self.container.env.add(name='MODEL_REGION', value='eu')
        runner = make_runner()
        self.execute(runner)
        region.value = 'us'
        self.execute(runner)
        self.assertEqual(self.dispatch.call_count, 2)

    def test_equivalent_runner_environment_forms_share_cache(self):
        for environment in [
            {'MODEL_REGION': 'eu'},
            ['MODEL_REGION=eu'],
            [('MODEL_REGION', 'eu')],
        ]:
            self.execute(local.DockerRunner(environment=environment))
        self.dispatch.assert_called_once()

    @parameterized.named_parameters(('global', True), ('task', False))
    def test_disabled_cache_executes_each_time(self, disable_globally):
        if disable_globally:
            self.get_cache.return_value = None
        else:
            self.task_spec.caching_options.enable_cache = False
        for region in ['eu', 'eu', 'us']:
            self.execute(
                local.DockerRunner(environment={'MODEL_REGION': region})
            )
        self.assertEqual(self.dispatch.call_count, 3)

    def test_explicit_custom_key_preserves_reuse(self):
        self.task_spec.caching_options.cache_key = 'intentional-shared-key'
        for region in ['eu', 'us']:
            self.execute(
                local.DockerRunner(environment={'MODEL_REGION': region})
            )
        self.dispatch.assert_called_once()

    def test_runner_configuration_is_unchanged(self):
        environment = {'MODEL_REGION': 'eu'}
        runner = local.DockerRunner(
            environment=environment, labels={'example': 'label'}
        )
        self.execute(runner)
        self.assertIs(runner.container_run_args['environment'], environment)
        self.assertEqual(
            runner.container_run_args,
            {
                'environment': {'MODEL_REGION': 'eu'},
                'labels': {'example': 'label'},
            },
        )
