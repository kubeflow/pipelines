# Copyright 2022 The Kubeflow Authors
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

import functools
import itertools
import os
import re
import subprocess
import tempfile
import unittest
from pathlib import Path
from typing import List
from unittest import mock

import click
import yaml
from absl.testing import parameterized
from click import testing

from kfp.cli import cli, compile_, output, pipeline
from kfp.cli import run as run_cli
from kfp.client import local_installation
from kfp.dsl import pipeline_context


class TestPipelineLookupScope(parameterized.TestCase):
    def setUp(self) -> None:
        super().setUp()
        self.runner = testing.CliRunner()
        self.client = self.enterContext(
            mock.patch('kfp.cli.cli.client.Client')
        ).return_value
        self.enterContext(mock.patch('kfp.cli.output.print_output'))
        self.package = self.enterContext(
            tempfile.NamedTemporaryFile(suffix='.yaml')
        ).name

    def invoke(self, command: str, options: list[str]) -> testing.Result:
        args = ['--namespace', 'run-ns']
        if command == 'version':
            args += [
                'pipeline',
                'create-version',
                self.package,
                '--pipeline-version',
                'v2',
            ]
        else:
            args += [
                'run',
                'create',
                '--experiment-name',
                'experiment',
                '--version',
                'version-id',
            ]
        return self.runner.invoke(cli.cli, args + options, obj={})

    @parameterized.product(
        command=['version', 'run'], namespace=[None, 'team-a', '']
    )
    def test_explicit_scope_and_shared_default(
        self, command: str, namespace: str | None
    ) -> None:
        self.client.get_pipeline_id.return_value = 'pipeline-id'
        options = ['--pipeline-name', 'training']
        if namespace is not None:
            options += ['--pipeline-namespace', namespace]
        result = self.invoke(command, options)
        self.assertEqual(result.exit_code, 0, result.exception)
        self.client.get_pipeline_id.assert_called_once_with(
            name='training', namespace=namespace
        )
        operation = (
            self.client.upload_pipeline_version
            if command == 'version'
            else self.client.run_pipeline
        )
        operation.assert_called_once()
        self.assertEqual(
            operation.call_args.kwargs['pipeline_id'], 'pipeline-id'
        )
        if command == 'run':
            self.assertEqual(
                operation.call_args.kwargs['version_id'], 'version-id'
            )

    @parameterized.product(
        command=['version', 'run'], namespace=[None, 'team-a']
    )
    def test_missing_name_has_actionable_error_without_mutation(
        self, command: str, namespace: str | None
    ) -> None:
        self.client.get_pipeline_id.return_value = None
        options = ['--pipeline-name', 'training']
        if namespace is not None:
            options += ['--pipeline-namespace', namespace]
        result = self.invoke(command, options)
        self.assertEqual(result.exit_code, 1)
        self.assertIn('was not found', result.output)
        self.assertIn(
            'team-a' if namespace else 'shared pipelines', result.output
        )
        self.assertIn('--pipeline-namespace', result.output)
        self.assertIn('--pipeline-id', result.output)
        self.client.get_pipeline_id.assert_called_once_with(
            name='training', namespace=namespace
        )
        self.client.create_experiment.assert_not_called()
        self.client.run_pipeline.assert_not_called()
        self.client.upload_pipeline_version.assert_not_called()

    @parameterized.parameters('version', 'run')
    def test_id_bypasses_name_lookup(self, command: str) -> None:
        result = self.invoke(command, ['--pipeline-id', 'pipeline-id'])
        self.assertEqual(result.exit_code, 0, result.exception)
        self.client.get_pipeline_id.assert_not_called()

    @parameterized.parameters('version', 'run')
    def test_scope_with_id_is_rejected(self, command: str) -> None:
        result = self.invoke(
            command,
            ['--pipeline-id', 'pipeline-id', '--pipeline-namespace', 'team-a'],
        )
        self.assertEqual(result.exit_code, 2)
        self.assertIn('--pipeline-name', result.output)
        self.client.get_pipeline_id.assert_not_called()
        self.client.create_experiment.assert_not_called()
        self.client.run_pipeline.assert_not_called()
        self.client.upload_pipeline_version.assert_not_called()

    @parameterized.product(
        selectors=[[], ['--pipeline-name', 'training', '--pipeline-id', 'id']],
        namespace=[[], ['--pipeline-namespace', 'team-a']],
    )
    def test_version_requires_exactly_one_parent_selector(
        self, selectors: list[str], namespace: list[str]
    ) -> None:
        result = self.invoke('version', selectors + namespace)
        self.assertEqual(result.exit_code, 2, result.exception)
        self.assertIn(
            'Specify exactly one of --pipeline-id and --pipeline-name.',
            result.output,
        )
        self.client.get_pipeline_id.assert_not_called()
        self.client.upload_pipeline_version.assert_not_called()

    @parameterized.named_parameters(
        ('without_name', []),
        (
            'with_name_and_id',
            ['--pipeline-name', 'training', '--pipeline-id', 'pipeline-id'],
        ),
    )
    def test_run_scope_requires_name_without_id(
        self, options: list[str]
    ) -> None:
        result = self.invoke(
            'run', options + ['--pipeline-namespace', 'team-a']
        )
        self.assertEqual(result.exit_code, 2)
        self.assertIn('--pipeline-name without --pipeline-id', result.output)
        self.client.get_pipeline_id.assert_not_called()
        self.client.create_experiment.assert_not_called()
        self.client.run_pipeline.assert_not_called()
        self.client.upload_pipeline_version.assert_not_called()


class TestCliNounAliases(unittest.TestCase):
    def setUp(self):
        runner = testing.CliRunner()
        self.invoke = functools.partial(
            runner.invoke, cli=cli.cli, catch_exceptions=False, obj={}
        )

    def test_aliases_singular(self):
        result = self.invoke(args=['component'])
        self.assertEqual(result.exit_code, 0)

    def test_aliases_plural(self):
        result = self.invoke(args=['components'])
        self.assertEqual(result.exit_code, 0)

    def test_aliases_fails(self):
        result = self.invoke(args=['componentss'])
        self.assertEqual(result.exit_code, 2)
        self.assertEqual(
            "Error: Unrecognized command 'componentss'\n", result.output
        )


class TestAliases(unittest.TestCase):
    def setUp(self):
        runner = testing.CliRunner()
        self.invoke = functools.partial(
            runner.invoke, cli=cli.cli, catch_exceptions=True, obj={}
        )

    def test_aliases_singular(self):
        result = self.invoke(args=['component'])
        self.assertEqual(result.exit_code, 0)

    def test_aliases_plural(self):
        result = self.invoke(args=['components'])
        self.assertEqual(result.exit_code, 0)

    def test_aliases_fails(self):
        result = self.invoke(args=['componentss'])
        self.assertEqual(result.exit_code, 2)
        self.assertEqual(
            "Error: Unrecognized command 'componentss'\n", result.output
        )


class TestCliAutocomplete(parameterized.TestCase):
    def setUp(self):
        runner = testing.CliRunner()
        self.invoke = functools.partial(
            runner.invoke, cli=cli.cli, catch_exceptions=False, obj={}
        )

    @parameterized.parameters(['bash', 'zsh', 'fish'])
    def test_show_autocomplete(self, shell):
        result = self.invoke(args=['--show-completion', shell])
        expected = cli._create_completion(shell)
        self.assertIn(expected, result.output)
        self.assertEqual(result.exit_code, 0)

    @parameterized.parameters(['bash', 'zsh', 'fish'])
    def test_install_autocomplete_with_empty_file(self, shell):
        with tempfile.TemporaryDirectory() as tempdir:
            with mock.patch('os.path.expanduser', return_value=tempdir):
                temp_path = os.path.join(tempdir, *cli.SHELL_FILES[shell])
                os.makedirs(os.path.dirname(temp_path), exist_ok=True)

                result = self.invoke(args=['--install-completion', shell])
                expected = cli._create_completion(shell)

                with open(temp_path) as f:
                    last_line = f.readlines()[-1]
                self.assertEqual(expected + '\n', last_line)
                self.assertEqual(result.exit_code, 0)

    @parameterized.parameters(
        list(itertools.product(['bash', 'zsh', 'fish'], [True, False]))
    )
    def test_install_autocomplete_with_unempty_file(
        self, shell, has_trailing_newline
    ):
        with tempfile.TemporaryDirectory() as tempdir:
            with mock.patch('os.path.expanduser', return_value=tempdir):
                temp_path = os.path.join(tempdir, *cli.SHELL_FILES[shell])
                os.makedirs(os.path.dirname(temp_path), exist_ok=True)

                existing_file_contents = [
                    'something\n',
                    'something else' + ('\n' if has_trailing_newline else ''),
                ]
                with open(temp_path, 'w') as f:
                    f.writelines(existing_file_contents)

                result = self.invoke(args=['--install-completion', shell])
                expected = cli._create_completion(shell)

                with open(temp_path) as f:
                    last_line = f.readlines()[-1]
                self.assertEqual(expected + '\n', last_line)
                self.assertEqual(result.exit_code, 0)


class TestCliVersion(unittest.TestCase):
    def setUp(self):
        runner = testing.CliRunner()
        self.invoke = functools.partial(
            runner.invoke, cli=cli.cli, catch_exceptions=False, obj={}
        )

    def test_version(self):
        result = self.invoke(args=['--version'])
        self.assertEqual(result.exit_code, 0)
        matches = re.match(r'^kfp \d+\.\d+\.\d+.*', result.output)
        self.assertTrue(matches)


class TestCliOfTheLocalInstallation(unittest.TestCase):
    """Tests ``kfp --endpoint local``."""

    def setUp(self):
        runner = testing.CliRunner()
        self.invoke = functools.partial(runner.invoke, cli=cli.cli, obj={})

    def test_says_why_there_is_nothing_to_connect_to(self):
        with mock.patch(
            'kfp.client.local_installation.endpoints',
            side_effect=local_installation.LocalInstallationError(
                'No local installation is running. Start one with '
                '"kfp local ui" or "kfp local server".'
            ),
        ):
            result = self.invoke(args=['--endpoint', 'local', 'run', 'list'])
        self.assertEqual(result.exit_code, 1)
        self.assertIn('No local installation is running', result.output)
        self.assertIn('kfp local ui', result.output)
        # A reason to act on, not a failure of the command.
        self.assertNotIn('Traceback', result.output)
        self.assertNotIsInstance(
            result.exception, local_installation.LocalInstallationError
        )


class TestPipelineVersionCommands(unittest.TestCase):
    def setUp(self):
        self.context = click.Context(pipeline.pipeline)
        self.client = mock.Mock()
        self.context.obj = {
            'client': self.client,
            'output': output.OutputFormat.table,
        }
        self.version = mock.Mock()

    @mock.patch('kfp.cli.pipeline.output.print_output')
    def test_get_version_uses_pipeline_version_output(self, mock_print_output):
        self.client.get_pipeline_version.return_value = self.version

        with self.context:
            pipeline.get_version.callback(
                pipeline_id='pipeline-id', version_id='version-id'
            )

        mock_print_output.assert_called_once_with(
            self.version,
            output.ModelType.PIPELINE_VERSION,
            output.OutputFormat.table,
        )

    @mock.patch('kfp.cli.pipeline.output.print_output')
    def test_create_version_uses_pipeline_version_output(
        self, mock_print_output
    ):
        self.client.upload_pipeline_version.return_value = self.version

        with self.context:
            pipeline.create_version.callback(
                package_file='pipeline.yaml',
                pipeline_version='version-name',
                pipeline_id='pipeline-id',
                pipeline_name=None,
                description=None,
            )

        mock_print_output.assert_called_once_with(
            self.version,
            output.ModelType.PIPELINE_VERSION,
            output.OutputFormat.table,
        )


class TestDslCompile(parameterized.TestCase):
    def invoke(self, args: List[str]) -> testing.Result:
        starting_args = ['dsl', 'compile']
        args = starting_args + args
        runner = testing.CliRunner()
        return runner.invoke(
            cli=cli.cli, args=args, catch_exceptions=False, obj={}
        )

    def invoke_deprecated(self, args: List[str]) -> testing.Result:
        runner = testing.CliRunner()
        return runner.invoke(
            cli=compile_.compile_, args=args, catch_exceptions=False, obj={}
        )

    def test_deprecated_command_is_found(self):
        result = self.invoke_deprecated(['--help'])
        self.assertEqual(result.exit_code, 0)

    def test_deprecation_warning(self):
        res = subprocess.run(['dsl-compile', '--help'], capture_output=True)
        self.assertIn(
            'Deprecated. Please use `kfp dsl compile` instead.)',
            res.stdout.decode('utf-8'),
        )


info_dict = cli.cli.to_info_dict(ctx=click.Context(cli.cli))
commands_dict = {
    command: list(body.get('commands', {}).keys())
    for command, body in info_dict['commands'].items()
}
noun_verb_list = [
    (noun, verb) for noun, verbs in commands_dict.items() for verb in verbs
]


class TestSmokeTestAllCommandsWithHelp(parameterized.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.runner = testing.CliRunner()

        cls.vals = [('run', 'list')]

    @parameterized.parameters(*noun_verb_list)
    def test(self, noun: str, verb: str):
        with mock.patch('kfp.cli.cli.client.Client'):
            result = self.runner.invoke(
                args=[noun, verb, '--help'],
                cli=cli.cli,
                catch_exceptions=False,
                obj={},
            )
            self.assertTrue(result.output.startswith('Usage: '))
            self.assertEqual(result.exit_code, 0)


class TestKfpDslCompile(unittest.TestCase):
    def setUp(self) -> None:
        self.temp_dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp_dir.cleanup)

    def invoke(self, args):
        starting_args = ['dsl', 'compile']
        args = starting_args + args
        runner = testing.CliRunner()
        return runner.invoke(
            cli=cli.cli, args=args, catch_exceptions=False, obj={}
        )

    def create_pipeline_file(self):
        pipeline_code = b"""
from kfp import dsl

@dsl.component
def my_component():
    pass

@dsl.pipeline(name="tiny-pipeline")
def my_pipeline(count: int = 5) -> None:
    my_component_task = my_component()
"""
        temp_pipeline = tempfile.NamedTemporaryFile(
            suffix='.py', dir=self.temp_dir.name, delete=False
        )
        temp_pipeline.write(pipeline_code)
        temp_pipeline.flush()
        return temp_pipeline

    def load_output_yaml(self, output_file):
        with open(output_file, 'r') as f:
            return yaml.safe_load(f)

    def pipeline_parameter_args(self, output_file: str) -> list[str]:
        with self.create_pipeline_file() as pipeline_file:
            pipeline_path = pipeline_file.name
        return [
            '--py',
            pipeline_path,
            '--output',
            output_file,
            '--pipeline-parameters',
        ]

    def test_compile_accepts_object_pipeline_parameters(self) -> None:
        output_file = os.path.join(self.temp_dir.name, 'pipeline.yaml')
        args = self.pipeline_parameter_args(output_file)
        for value, expected in (('{}', 5), ('{"count": 0}', 0)):
            with self.subTest(value=value):
                result = self.invoke([*args, value])
                self.assertEqual(result.exit_code, 0, result.output)
                spec = self.load_output_yaml(output_file)
                params = spec['root']['inputDefinitions']['parameters']
                self.assertEqual(params['count']['defaultValue'], expected)

    def test_compile_rejects_non_object_pipeline_parameters(self) -> None:
        output_file = os.path.join(self.temp_dir.name, 'pipeline.yaml')
        args = self.pipeline_parameter_args(output_file)
        for value in ('[]', '[1]', '0', 'false', 'null', '"text"'):
            with self.subTest(value=value):
                result = self.invoke([*args, value])
                self.assertEqual(result.exit_code, 2, result.output)
                self.assertIn('--pipeline-parameters', result.output)
                self.assertIn('JSON object', result.output)
                self.assertFalse(os.path.exists(output_file))

    def test_non_object_pipeline_parameters_preserve_existing_output(
        self,
    ) -> None:
        output_file = Path(self.temp_dir.name, 'pipeline.yaml')
        original = b'previous: output\n'
        output_file.write_bytes(original)
        args = self.pipeline_parameter_args(str(output_file))

        result = self.invoke([*args, 'null'])

        self.assertEqual(output_file.read_bytes(), original)
        self.assertEqual(result.exit_code, 2, result.output)

    def test_compile_with_caching_flag_enabled(self):
        temp_pipeline = self.create_pipeline_file()
        output_file = os.path.join(self.temp_dir.name, 'test_output.yaml')

        result = self.invoke(
            ['--py', temp_pipeline.name, '--output', output_file]
        )
        self.assertEqual(result.exit_code, 0)

        output_data = self.load_output_yaml(output_file)
        self.assertIn('root', output_data)
        self.assertIn('tasks', output_data['root']['dag'])
        for task in output_data['root']['dag']['tasks'].values():
            self.assertIn('cachingOptions', task)
            caching_options = task['cachingOptions']
            self.assertEqual(caching_options.get('enableCache'), True)

    def test_compile_with_caching_flag_disabled(self):
        temp_pipeline = self.create_pipeline_file()
        output_file = os.path.join(self.temp_dir.name, 'test_output.yaml')

        result = self.invoke(
            [
                '--py',
                temp_pipeline.name,
                '--output',
                output_file,
                '--disable-execution-caching-by-default',
            ]
        )
        self.assertEqual(result.exit_code, 0)

        output_data = self.load_output_yaml(output_file)
        self.assertIn('root', output_data)
        self.assertIn('tasks', output_data['root']['dag'])
        for task in output_data['root']['dag']['tasks'].values():
            self.assertIn('cachingOptions', task)
            caching_options = task['cachingOptions']
            self.assertEqual(caching_options, {})

    def test_compile_with_caching_disabled_env_var(self):
        temp_pipeline = self.create_pipeline_file()
        output_file = os.path.join(self.temp_dir.name, 'test_output.yaml')

        with mock.patch.dict(
            os.environ, {'KFP_DISABLE_EXECUTION_CACHING_BY_DEFAULT': 'true'}
        ):
            result = self.invoke(
                ['--py', temp_pipeline.name, '--output', output_file]
            )
            self.assertEqual(result.exit_code, 0)

        output_data = self.load_output_yaml(output_file)
        self.assertIn('root', output_data)
        self.assertIn('tasks', output_data['root']['dag'])
        for task in output_data['root']['dag']['tasks'].values():
            self.assertIn('cachingOptions', task)
            caching_options = task['cachingOptions']
            self.assertEqual(caching_options, {})

    def test_compile_restores_caching_default(self) -> None:
        """Apply the CLI option without changing later SDK compilations."""
        output_file = os.path.join(self.temp_dir.name, 'pipeline.yaml')
        for original_default in (True, False):
            for disable_caching in (True, False):
                with (
                    self.subTest(
                        original_default=original_default,
                        disable_caching=disable_caching,
                    ),
                    mock.patch.object(
                        pipeline_context.Pipeline,
                        '_execution_caching_default',
                        original_default,
                    ),
                    self.create_pipeline_file() as temp_pipeline,
                ):
                    args = ['--py', temp_pipeline.name, '--output', output_file]
                    if disable_caching:
                        args.append('--disable-execution-caching-by-default')
                    result = self.invoke(args)
                    self.assertEqual(result.exit_code, 0)
                    self.assertEqual(
                        pipeline_context.Pipeline.get_execution_caching_default(),
                        original_default,
                    )
                    output_data = self.load_output_yaml(output_file)
                    for task in output_data['root']['dag']['tasks'].values():
                        self.assertEqual(
                            task['cachingOptions'].get('enableCache', False),
                            not disable_caching,
                        )

    def test_compile_restores_caching_default_after_error(self) -> None:
        """Restore the default when loading or compiling a pipeline fails."""
        with self.create_pipeline_file() as temp_pipeline:
            output_file = os.path.join(self.temp_dir.name, 'pipeline.yaml')
            for original_default in (True, False):
                for target in (
                    'collect_pipeline_or_component_func',
                    'compiler.Compiler.compile',
                ):
                    with (
                        self.subTest(
                            original_default=original_default, target=target
                        ),
                        mock.patch.object(
                            pipeline_context.Pipeline,
                            '_execution_caching_default',
                            original_default,
                        ),
                        mock.patch(
                            f'kfp.cli.compile_.{target}',
                            side_effect=ValueError('compilation failed'),
                        ),
                    ):
                        args = [
                            '--py',
                            temp_pipeline.name,
                            '--output',
                            output_file,
                        ]
                        if original_default:
                            args.append(
                                '--disable-execution-caching-by-default'
                            )
                        with self.assertRaisesRegex(
                            ValueError, 'compilation failed'
                        ):
                            self.invoke(args)
                        self.assertEqual(
                            pipeline_context.Pipeline.get_execution_caching_default(),
                            original_default,
                        )

    def test_compile_with_kubernetes_manifest_format(self):
        with (
            tempfile.NamedTemporaryFile(
                suffix='.py', delete=True
            ) as temp_pipeline,
            tempfile.NamedTemporaryFile(
                suffix='.yaml', delete=True
            ) as output_file,
            tempfile.NamedTemporaryFile(
                suffix='.yaml', delete=True
            ) as output_file2,
        ):
            temp_pipeline.write(b"""
from kfp import dsl

@dsl.component
def my_component():
    pass

@dsl.pipeline(name="iris-pipeline")
def iris_pipeline():
    my_component()
""")
            temp_pipeline.flush()
            pipeline_name = 'iris-pipeline'
            pipeline_display_name = 'IrisPipeline'
            pipeline_version_name = 'iris-pipeline-v1'
            pipeline_version_display_name = 'IrisPipelineVersion'
            namespace = 'test-namespace'

            # Test with --kubernetes-manifest-format flag
            result = self.invoke(
                [
                    '--py',
                    temp_pipeline.name,
                    '--output',
                    output_file.name,
                    '--kubernetes-manifest-format',
                    '--pipeline-display-name',
                    pipeline_display_name,
                    '--pipeline-version-name',
                    pipeline_version_name,
                    '--pipeline-version-display-name',
                    pipeline_version_display_name,
                    '--namespace',
                    namespace,
                    '--include-pipeline-manifest',
                ]
            )
            self.assertEqual(result.exit_code, 0)

            with open(output_file.name, 'r') as f:
                docs = list(yaml.safe_load_all(f))
            kinds = [doc['kind'] for doc in docs]
            self.assertIn('Pipeline', kinds)
            self.assertIn('PipelineVersion', kinds)
            pipeline_doc = next(
                doc for doc in docs if doc['kind'] == 'Pipeline'
            )
            pipeline_version_doc = next(
                doc for doc in docs if doc['kind'] == 'PipelineVersion'
            )
            self.assertEqual(pipeline_doc['metadata']['name'], pipeline_name)
            self.assertEqual(pipeline_doc['metadata']['namespace'], namespace)
            self.assertEqual(
                pipeline_doc['spec']['displayName'], pipeline_display_name
            )
            self.assertEqual(
                pipeline_version_doc['metadata']['name'], pipeline_version_name
            )
            self.assertEqual(
                pipeline_version_doc['metadata']['namespace'], namespace
            )
            self.assertEqual(
                pipeline_version_doc['spec']['displayName'],
                pipeline_version_display_name,
            )
            self.assertEqual(
                pipeline_version_doc['spec']['pipelineName'], pipeline_name
            )

            # include_pipeline_manifest False
            result = self.invoke(
                [
                    '--py',
                    temp_pipeline.name,
                    '--output',
                    output_file2.name,
                    '--kubernetes-manifest-format',
                    '--pipeline-display-name',
                    pipeline_display_name,
                    '--pipeline-version-name',
                    pipeline_version_name,
                    '--pipeline-version-display-name',
                    pipeline_version_display_name,
                    '--namespace',
                    namespace,
                ]
            )
            self.assertEqual(result.exit_code, 0)

            with open(output_file2.name, 'r') as f:
                docs = list(yaml.safe_load_all(f))
            kinds = [doc['kind'] for doc in docs]
            self.assertNotIn('Pipeline', kinds)
            self.assertIn('PipelineVersion', kinds)
            self.assertEqual(len(kinds), 1)
            pipeline_version_doc = docs[0]
            self.assertEqual(
                pipeline_version_doc['metadata']['name'], pipeline_version_name
            )
            self.assertEqual(
                pipeline_version_doc['metadata']['namespace'], namespace
            )
            self.assertEqual(
                pipeline_version_doc['spec']['displayName'],
                pipeline_version_display_name,
            )
            self.assertEqual(
                pipeline_version_doc['spec']['pipelineName'], pipeline_name
            )

    def test_compile_manifest_options_without_format_flag(self):
        with (
            tempfile.NamedTemporaryFile(
                suffix='.py', delete=True
            ) as temp_pipeline,
            tempfile.NamedTemporaryFile(
                suffix='.yaml', delete=True
            ) as output_file,
        ):
            temp_pipeline.write(b"""
from kfp import dsl

@dsl.component
def my_component():
    pass

@dsl.pipeline(name="iris-pipeline")
def iris_pipeline():
    my_component()
""")
            temp_pipeline.flush()
            pipeline_display_name = 'IrisPipeline'
            pipeline_version_name = 'iris-pipeline-v1'
            pipeline_version_display_name = 'IrisPipelineVersion'
            namespace = 'test-namespace'

            result = self.invoke(
                [
                    '--py',
                    temp_pipeline.name,
                    '--output',
                    output_file.name,
                    '--pipeline-display-name',
                    pipeline_display_name,
                    '--pipeline-version-name',
                    pipeline_version_name,
                    '--pipeline-version-display-name',
                    pipeline_version_display_name,
                    '--namespace',
                    namespace,
                    '--include-pipeline-manifest',
                ]
            )
            self.assertEqual(result.exit_code, 0)
            self.assertIn(
                'Warning: Kubernetes manifest options were provided but --kubernetes-manifest-format was not set',
                result.output,
            )
            # Should only output a regular pipeline spec, not Kubernetes manifests
            with open(output_file.name, 'r') as f:
                doc = yaml.safe_load(f)
            self.assertIn('pipelineInfo', doc)


class TestDisplayRunWatch(parameterized.TestCase):
    def setUp(self):
        self.client = mock.Mock()
        patcher = mock.patch('kfp.cli.run.output.print_output')
        self.addCleanup(patcher.stop)
        patcher.start()
        sleep_patcher = mock.patch('kfp.cli.run.time.sleep')
        self.addCleanup(sleep_patcher.stop)
        sleep_patcher.start()

    def test_watch_keeps_polling_while_paused(self):
        # A paused run can be resumed, so watching must not stop on PAUSED.
        self.client.get_run.side_effect = [
            mock.Mock(state='RUNNING'),
            mock.Mock(state='PAUSED'),
            mock.Mock(state='SUCCEEDED'),
        ]

        run_cli.display_run(
            self.client, 'run-id', watch=True, output_format='table'
        )

        self.assertEqual(self.client.get_run.call_count, 3)

    @parameterized.parameters('SUCCEEDED', 'SKIPPED', 'FAILED', 'CANCELED')
    def test_watch_stops_on_terminal_state(self, state):
        self.client.get_run.side_effect = [
            mock.Mock(state='RUNNING'),
            mock.Mock(state=state),
        ]

        run_cli.display_run(
            self.client, 'run-id', watch=True, output_format='table'
        )

        self.assertEqual(self.client.get_run.call_count, 2)


if __name__ == '__main__':
    unittest.main()
