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
"""Regression coverage for Python packaging and dependency tooling."""

import fnmatch
import json
import os
import re
import shlex
import shutil
import subprocess
import sys
import tempfile
import textwrap
import tomllib
import unittest
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[3]
EXPORTS = (
    'requirements.txt',
    'sdk/python/requirements.txt',
)
PACKAGE_PATHS = {
    'kfp-pipeline-spec': 'api/v2alpha1/python',
    'kfp-server-api': 'backend/api/v2beta1/python_http_client',
    'kfp': 'sdk/python',
    'kfp-kubernetes': 'kubernetes_platform/python',
}
# kfp-local builds by artifact: source, runner and container image. The image's
# glibc is the oldest the wheel supports.
KFP_LOCAL_BUILDS = {
    'kfp-local-linux-x86_64': (
        'local',
        'ubuntu-24.04',
        'quay.io/pypa/manylinux_2_28_x86_64',
    ),
    'kfp-local-linux-aarch64': (
        'local',
        'ubuntu-24.04-arm',
        'quay.io/pypa/manylinux_2_28_aarch64',
    ),
    'kfp-local-macos-x86_64': ('local', 'macos-15-intel', ''),
    'kfp-local-macos-arm64': ('local', 'macos-15', ''),
}


class PythonPackagingTest(unittest.TestCase):
    def test_soupsieve_is_patched_across_all_python_markers(self) -> None:
        lock = tomllib.loads((ROOT / 'uv.lock').read_text())
        for package in lock['package']:
            if package['name'] == 'soupsieve':
                with self.subTest(version=package['version']):
                    self.assertGreaterEqual(
                        int(package['version'].split('.')[0]), 4
                    )

    def test_gcpc_and_protobuf_supported_dependency_graph(self) -> None:
        workspace = tomllib.loads((ROOT / 'pyproject.toml').read_text())
        sdk = tomllib.loads((ROOT / 'sdk/python/pyproject.toml').read_text())
        lock = tomllib.loads((ROOT / 'uv.lock').read_text())
        self.assertIn(
            'google-cloud-pipeline-components>=2.23.1',
            workspace['project']['optional-dependencies']['test'],
        )
        for requirements in (
            workspace['tool']['uv']['constraint-dependencies'],
            sdk['project']['dependencies'],
        ):
            self.assertIn('protobuf>=6.33.5,<7', requirements)
        versions = {
            package['name']: package['version']
            for package in lock['package']
            if package['name']
            in ('google-cloud-pipeline-components', 'protobuf')
        }
        self.assertGreaterEqual(
            tuple(
                map(
                    int, versions['google-cloud-pipeline-components'].split('.')
                )
            ),
            (2, 23, 1),
        )
        self.assertEqual(versions['protobuf'].split('.')[0], '6')

    def test_status_proto_frontend_script_triggers_ci(self) -> None:
        workflow = yaml.load(
            (ROOT / '.github/workflows/ci-scripts-tests.yml').read_text(),
            Loader=yaml.BaseLoader,
        )
        self.assertIn(
            'frontend/scripts/pipelinespec.sh',
            workflow['on']['pull_request']['paths'],
        )

    def test_status_proto_offline(self) -> None:
        source = Path('backend/api/v2/google/rpc/status.proto')
        for directory, command in (
            ('api', ['make', 'fetch-googleapis']),
            ('frontend', ['bash', 'scripts/pipelinespec.sh']),
        ):
            with (
                self.subTest(directory=directory),
                tempfile.TemporaryDirectory() as tmp,
            ):
                root = Path(tmp)
                for path in (
                    source,
                    Path('api/Makefile'),
                    Path('frontend/scripts/pipelinespec.sh'),
                ):
                    (root / path).parent.mkdir(parents=True, exist_ok=True)
                    shutil.copyfile(ROOT / path, root / path)
                for tool in ('wget', 'curl', 'protoc'):
                    stub = root / tool
                    code = 0 if tool == 'protoc' else 22
                    stub.write_text(f'#!/bin/sh\nexit {code}\n')
                    stub.chmod(0o755)
                target = root / 'api/v2alpha1/google/rpc/status.proto'
                target.parent.mkdir(parents=True)
                target.write_text('partial download')
                subprocess.run(
                    command,
                    cwd=root / directory,
                    env={'PATH': f'{root}{os.pathsep}{os.environ["PATH"]}'},
                    check=True,
                )
                self.assertEqual(
                    target.read_bytes(), (ROOT / source).read_bytes()
                )

    def test_backend_compiler_reuses_proto_downloader(self) -> None:
        """Keep compiler dependencies and retry behavior in the API
        Makefile."""
        compiler = (
            (ROOT / 'backend/Dockerfile')
            .read_text()
            .split(' AS compiler\n', 1)[1]
            .split('# 3. Start', 1)[0]
        )
        self.assertIn('COPY api/Makefile ./api/Makefile', compiler)
        source = 'backend/api/v2/google/rpc/status.proto'
        self.assertIn(f'COPY {source} ./{source}', compiler)
        self.assertIn(
            'RUN make -C api fetch-protos && \\\n'
            '    python3 /workspace/api/v2alpha1/python/generate_proto.py',
            compiler,
        )
        self.assertNotIn('raw.githubusercontent.com', compiler)
        dependencies = next(
            line
            for line in compiler.splitlines()
            if line.startswith('RUN apt-get')
        ).split()
        for tool in ('make', 'git', 'wget', 'protobuf-compiler'):
            self.assertIn(tool, dependencies)

    def test_lockfile_validation_covers_release_pushes(self) -> None:
        """Check every master/release push while retaining filtered PR
        checks."""
        workflow = (ROOT / '.github/workflows/check-uv-lock.yml').read_text()
        push, pull_request = workflow.split('  push:\n', 1)[1].split(
            '  pull_request:\n', 1
        )
        self.assertNotIn('paths:', push)
        self.assertNotIn('paths-ignore:', push)
        branch_list = re.search(r'branches: \[([^\]]+)\]', push)
        if branch_list is None:
            self.fail('Lockfile workflow has no push branch list')
        patterns = [
            branch.strip().strip('\'"')
            for branch in branch_list.group(1).split(',')
        ]
        for branch, expected in (
            ('master', True),
            ('release-2.17', True),
            ('release-2.18', True),
            ('release-3.0', True),
            ('feature', False),
        ):
            with self.subTest(branch=branch):
                self.assertEqual(
                    any(
                        fnmatch.fnmatchcase(branch, pattern)
                        for pattern in patterns
                    ),
                    expected,
                )
        pull_request = pull_request.split('\njobs:', 1)[0]
        for path in (
            '**/pyproject.toml',
            'uv.lock',
            '.github/workflows/check-uv-lock.yml',
        ):
            self.assertIn(f"'{path}'", pull_request)

    def test_publishing_setup_is_independent_of_source_tag(self) -> None:
        """Keep legacy tag setup independent and publishing dry-run guarded."""
        workflow = (ROOT / '.github/workflows/publish-packages.yml').read_text()
        # Only a tag with kfp-local has the local Go setup action; other tags
        # skip the step.
        local_actions = [
            step
            for job in yaml.safe_load(workflow)['jobs'].values()
            for step in job['steps']
            if step.get('uses', '').startswith('./')
        ]
        self.assertEqual(
            [(step['uses'], step['if']) for step in local_actions],
            [
                (
                    './.github/actions/setup-go',
                    "${{ matrix.package.name == 'kfp-local' }}",
                )
            ],
        )
        self.assertNotIn('uv sync', workflow)
        self.assertIn('uses: actions/setup-python@', workflow)
        self.assertIn('uses: astral-sh/setup-uv@', workflow)
        self.assertEqual(
            workflow.count('ref: ${{ github.event.inputs.tag }}'), 2
        )
        self.assertIn(
            "if: ${{ github.event.inputs.dry_run == 'false' }}", workflow
        )
        self.assertIn(
            "if: ${{ github.event.inputs.dry_run == 'true' }}", workflow
        )
        self.assertIn('TWINE_VERSION: "7.0.0"', workflow)
        self.assertIn('TWINE_PYTHON_VERSION: "3.12"', workflow)

    def test_tag_selection_only_publishes_owned_distributions(self) -> None:
        """Select only kfp for unified tags and preserve all legacy choices."""
        workflow = (ROOT / '.github/workflows/publish-packages.yml').read_text()
        selector = re.search(
            r"python3 - <<'PY'\n(.*?)^          PY",
            workflow,
            re.MULTILINE | re.DOTALL,
        ).group(1)
        import json

        for unified, local in ((False, False), (True, False), (True, True)):
            for selected in ('all', *PACKAGE_PATHS, 'kfp-local'):
                with self.subTest(
                    unified=unified, local=local, selected=selected
                ):
                    with tempfile.TemporaryDirectory() as directory:
                        root = Path(directory)
                        if local:
                            (root / 'local').mkdir()
                            (root / 'local/pyproject.toml').touch()
                        if unified:
                            initializer = (
                                root / 'sdk/python/kfp/server_api/__init__.py'
                            )
                            initializer.parent.mkdir(parents=True)
                            initializer.touch()
                        output = root / 'output'
                        result = subprocess.run(
                            [sys.executable, '-c', textwrap.dedent(selector)],
                            cwd=root,
                            capture_output=True,
                            text=True,
                            env={
                                **os.environ,
                                'GITHUB_OUTPUT': str(output),
                                'SELECTED_PACKAGE': selected,
                            },
                            check=False,
                        )
                        incompatible = (
                            not local
                            if selected == 'kfp-local'
                            else unified and selected not in ('all', 'kfp')
                        )
                        self.assertEqual(
                            result.returncode != 0, incompatible, result.stderr
                        )
                        if incompatible:
                            self.assertIn('not a distribution', result.stderr)
                        else:
                            actual = json.loads(
                                output.read_text().split('=', 1)[1]
                            )
                            expected = (
                                ['kfp'] if unified else list(PACKAGE_PATHS)
                            )
                            if local:
                                # One build for each platform.
                                expected += ['kfp-local'] * len(
                                    KFP_LOCAL_BUILDS
                                )
                            if selected != 'all':
                                expected = [
                                    name
                                    for name in expected
                                    if name == selected
                                ]
                            self.assertCountEqual(
                                [package['name'] for package in actual],
                                expected,
                            )
                            # Artifact names must be unique per build.
                            artifacts = [
                                package['artifact'] for package in actual
                            ]
                            self.assertEqual(
                                len(set(artifacts)), len(artifacts)
                            )
                            self.assertEqual(
                                {
                                    package['artifact']: (
                                        package['path'],
                                        package['runner'],
                                        package['container'].split(':')[0],
                                    )
                                    for package in actual
                                    if package['name'] == 'kfp-local'
                                },
                                KFP_LOCAL_BUILDS
                                if 'kfp-local' in expected
                                else {},
                            )
                            for package in actual:
                                if package['name'] != 'kfp-local':
                                    self.assertEqual(
                                        package['artifact'], package['name']
                                    )
                                    self.assertNotIn('runner', package)
                                    self.assertNotIn('container', package)
                                elif package['container']:
                                    # Release images must be pinned.
                                    self.assertRegex(
                                        package['container'],
                                        r':[0-9.]+-[0-9]+@sha256:[0-9a-f]{64}$',
                                    )

    def test_publishing_builds_the_kfp_local_wheel_with_its_build_script(
        self,
    ) -> None:
        """A plain build of kfp-local has no server or UI to put in the
        wheel."""
        workflow = (ROOT / '.github/workflows/publish-packages.yml').read_text()
        build = textwrap.dedent(
            workflow.split('      - name: Build selected distribution\n', 1)[1]
            .split('        run: |\n', 1)[1]
            .split('      - name:', 1)[0]
        )
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'local').mkdir()
            fake_bin = root / 'bin'
            fake_bin.mkdir()
            uv = fake_bin / 'uv'
            uv.write_text(
                f'#!{sys.executable}\n'
                + textwrap.dedent("""
                from pathlib import Path
                import os
                import sys
                assert sys.argv[1:] == ['run', '--no-project', '--python', '3.11', 'local/build.py'], sys.argv
                assert os.environ['GOPROXY'] == 'https://proxy.golang.org|direct'
                # In a container the checkout has another owner, so git (used by
                # the Go build) rejects it unless marked safe.
                import subprocess
                safe = subprocess.check_output(['git', 'config', '--global', '--get-all', 'safe.directory'], text=True).split()
                assert os.path.realpath(safe[0]) == os.path.realpath(os.getcwd()), safe
                output = Path('local/dist')
                output.mkdir()
                (output / 'kfp_local-1.0-py3-none-macosx_13_0_arm64.whl').touch()
            """)
            )
            uv.chmod(0o755)
            uvx = fake_bin / 'uvx'
            uvx.write_text(
                f'#!{sys.executable}\n'
                + textwrap.dedent("""
                from pathlib import Path
                import sys
                assert sys.argv[1:7] == ['--python', '3.12', '--from', 'twine==7.0.0', 'twine', 'check']
                assert sys.argv[7:] == ['local/dist/kfp_local-1.0-py3-none-macosx_13_0_arm64.whl'], sys.argv
                Path('checked').touch()
            """)
            )
            uvx.chmod(0o755)
            environment = {
                key: value
                for key, value in os.environ.items()
                if key != 'GOPROXY'
            }
            result = subprocess.run(
                ['bash', '-e', '-c', build],
                cwd=root,
                env={
                    **environment,
                    'PATH': f'{fake_bin}{os.pathsep}{os.environ["PATH"]}',
                    # Not the configuration of whoever runs the test.
                    'GIT_CONFIG_GLOBAL': str(root / 'gitconfig'),
                    'PACKAGE_NAME': 'kfp-local',
                    'PACKAGE_PATH': 'local',
                    'PYTHON_VERSION': '3.11',
                    'TWINE_VERSION': '7.0.0',
                    'TWINE_PYTHON_VERSION': '3.12',
                },
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertTrue((root / 'checked').is_file())

    def test_publishing_builds_each_selected_tag_once(self) -> None:
        """Execute tag-owned builds once for old and unified layouts."""
        workflow = (ROOT / '.github/workflows/publish-packages.yml').read_text()
        build = textwrap.dedent(
            workflow.split('      - name: Build selected distribution\n', 1)[1]
            .split('        run: |\n', 1)[1]
            .split('      - name:', 1)[0]
        )
        make_directories = {
            'kfp': 'sdk',
            'kfp-pipeline-spec': 'api',
            'kfp-kubernetes': 'kubernetes_platform',
        }
        for legacy in (False, True):
            packages = PACKAGE_PATHS if legacy else {'kfp': 'sdk/python'}
            for package, relative_path in packages.items():
                with self.subTest(legacy=legacy, package=package):
                    with tempfile.TemporaryDirectory() as directory:
                        root = Path(directory)
                        source = root / relative_path
                        source.mkdir(parents=True)
                        metadata = 'setup.py' if legacy else 'pyproject.toml'
                        (source / metadata).touch()
                        if package in make_directories:
                            make_root = root / make_directories[package]
                            local = source.relative_to(make_root)
                            (make_root / 'Makefile').write_text(
                                '.PHONY: python\npython:\n'
                                f'\ttest -f {local}/{metadata}\n'
                                f'\tmkdir -p {local}/dist\n'
                                f'\ttouch {local}/dist/package.whl {local}/dist/package.tar.gz\n'
                                '\tprintf "build\\n" >> ../build-count\n'
                            )
                        fake_bin = root / 'bin'
                        fake_bin.mkdir()
                        uv = fake_bin / 'uv'
                        uv.write_text(
                            f'#!{sys.executable}\n'
                            + textwrap.dedent("""
                            from pathlib import Path
                            import sys
                            source = Path(sys.argv[2])
                            assert sys.argv[1:] == ['build', str(source), '--out-dir', str(source / 'dist')]
                            assert (source / 'setup.py').is_file()
                            output = source / 'dist'
                            output.mkdir()
                            (output / 'package.whl').touch()
                            (output / 'package.tar.gz').touch()
                            Path('build-count').write_text('build\\n')
                        """)
                        )
                        uv.chmod(0o755)
                        uvx = fake_bin / 'uvx'
                        uvx.write_text(
                            f'#!{sys.executable}\n'
                            + textwrap.dedent("""
                            from pathlib import Path
                            import sys
                            assert sys.argv[1:7] == ['--python', '3.12', '--from', 'twine==7.0.0', 'twine', 'check']
                            assert len(sys.argv[7:]) == 2
                            assert all(Path(path).is_file() for path in sys.argv[7:])
                        """)
                        )
                        uvx.chmod(0o755)
                        result = subprocess.run(
                            ['bash', '-e', '-c', build],
                            cwd=root,
                            env={
                                **os.environ,
                                'PATH': f'{fake_bin}{os.pathsep}{os.environ["PATH"]}',
                                'PACKAGE_NAME': package,
                                'PACKAGE_PATH': relative_path,
                                'TWINE_VERSION': '7.0.0',
                                'TWINE_PYTHON_VERSION': '3.12',
                            },
                            capture_output=True,
                            text=True,
                            check=False,
                        )
                        self.assertEqual(result.returncode, 0, result.stderr)
                        self.assertEqual(
                            (root / 'build-count').read_text(), 'build\n'
                        )

    def test_workspace_has_one_distribution_and_one_version(self) -> None:
        """Only kfp owns the bundled namespaces and release version."""
        sdk_metadata = (ROOT / 'sdk/python/pyproject.toml').read_text()
        workspace = (ROOT / 'pyproject.toml').read_text()
        for package in (
            'kfp-pipeline-spec',
            'kfp-server-api',
            'kfp-kubernetes',
        ):
            self.assertNotIn(package, sdk_metadata)
            self.assertNotIn(package, workspace)
        self.assertIn('kubernetes = []', sdk_metadata)
        for path in ('kubernetes', 'server_api'):
            self.assertIn(
                'from kfp.version import __version__',
                (ROOT / f'sdk/python/kfp/{path}/__init__.py').read_text(),
            )
        for path in (
            'api/v2alpha1/python/pyproject.toml',
            'backend/api/v2/python_http_client/pyproject.toml',
            'kubernetes_platform/python/pyproject.toml',
        ):
            self.assertFalse((ROOT / path).exists(), path)
        self.assertNotIn(
            'extend_path', (ROOT / 'sdk/python/kfp/__init__.py').read_text()
        )

    def test_exports_require_explicit_destination_and_omit_workspace(
        self,
    ) -> None:
        """Execute portable exports without recreating checkout manifests."""
        for provided in (False, True):
            with (
                self.subTest(provided=provided),
                tempfile.TemporaryDirectory() as directory,
            ):
                root = Path(directory)
                exporter = Path(
                    '.github/resources/scripts/export_python_requirements.sh'
                )
                (root / exporter).parent.mkdir(parents=True)
                shutil.copy2(ROOT / exporter, root / exporter)
                fake_bin = root / 'bin'
                fake_bin.mkdir()
                uv = fake_bin / 'uv'
                uv.write_text(
                    f'#!{sys.executable}\n'
                    + textwrap.dedent("""\
                    from pathlib import Path
                    import sys
                    for flag in ('--frozen', '--no-dev', '--no-hashes', '--no-emit-workspace'):
                        assert flag in sys.argv
                    output = Path(sys.argv[sys.argv.index('-o') + 1])
                    output.write_text('dependency==1.0\\n')
                """)
                )
                uv.chmod(0o755)
                caller = root / 'caller'
                caller.mkdir()
                command = ['bash', str(root / exporter)]
                if provided:
                    command.append('artifacts')
                result = subprocess.run(
                    command,
                    cwd=caller,
                    env={
                        **os.environ,
                        'PATH': f'{fake_bin}{os.pathsep}{os.environ["PATH"]}',
                    },
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(
                    result.returncode, 0 if provided else 2, result.stderr
                )
                if provided:
                    self.assertEqual(
                        sorted(
                            path.name
                            for path in (caller / 'artifacts').iterdir()
                        ),
                        ['kfp-requirements.txt', 'workspace-requirements.txt'],
                    )
                else:
                    self.assertIn('OUTPUT_DIRECTORY', result.stderr)
                for relative in EXPORTS:
                    self.assertFalse((root / relative).exists())

    def test_workspace_exports_are_not_source_manifests(self) -> None:
        for relative in EXPORTS:
            self.assertFalse((ROOT / relative).exists(), relative)
        maintenance = (ROOT / 'hack/update-all-requirements.sh').read_text()
        self.assertIn('uv lock', maintenance)
        self.assertNotIn('export_python_requirements', maintenance)

    def test_retired_publisher_fails_in_executed_and_sourced_modes(
        self,
    ) -> None:
        """Never publish a second distribution from the consolidated tree."""
        script = ROOT / 'kubernetes_platform/python/release.sh'
        for command in (
            ['bash', str(script)],
            ['bash', '-c', 'source "$1"', 'bash', str(script)],
        ):
            result = subprocess.run(
                command, capture_output=True, text=True, check=False
            )
            self.assertEqual(result.returncode, 1)
            self.assertIn('included in kfp', result.stderr)

    def test_readthedocs_bounds_font_download_concurrency(self) -> None:
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/readthedocs-builds.yml').read_text()
        )
        job = workflow['jobs']['test-readthedocs-builds']
        variable = 'SPHINX_IMMATERIAL_FONT_FETCH_MAX_WORKERS'
        environment = job.get('env', {})
        self.assertEqual(int(environment.get(variable, 128)), 4)
        self.assertFalse(job.get('continue-on-error', False))
        builds = [
            step
            for step in job['steps']
            if step['name']
            in ('Build KFP SDK Docs', 'Build KFP Kubernetes SDK Docs')
        ]
        self.assertEqual(len(builds), 2)
        for step in builds:
            with self.subTest(step=step['name']):
                effective = {**environment, **step.get('env', {})}
                self.assertEqual(int(effective[variable]), 4)
                self.assertEqual(
                    step['run'].strip(),
                    'uv run sphinx-build -b html . _build/html',
                )
                self.assertFalse(step.get('continue-on-error', False))

    def test_readthedocs_uses_generated_workspace_packages(self) -> None:
        """Build both documentation sites with uv rather than pip-installing
        root."""
        preparation = [
            'uv sync --frozen --extra docs',
            'make -C api fetch-protos',
            'uv run python api/v2alpha1/python/generate_proto.py',
            'uv run python kubernetes_platform/python/generate_proto.py',
        ]
        for config_path, docs_path in (
            ('.readthedocs.yml', 'docs'),
            (
                'kubernetes_platform/python/docs/.readthedocs.yml',
                'kubernetes_platform/python/docs',
            ),
        ):
            with self.subTest(config_path=config_path):
                config = (ROOT / config_path).read_text()
                self.assertNotIn('python:\n  install:', config)
                commands = [
                    line.removeprefix('    - ')
                    for line in config.split('  commands:\n', 1)[1].splitlines()
                ]
                self.assertEqual(commands[:-1], preparation)
                build = shlex.split(commands[-1])
                self.assertEqual(build[:3], ['uv', 'run', 'sphinx-build'])
                self.assertEqual(
                    build[-2:], [docs_path, '$READTHEDOCS_OUTPUT/html']
                )

    def test_server_generator_uses_sdk_version_and_rejects_v1(self) -> None:
        """Regenerate v2 metadata from the SDK and reject removed v1 APIs."""
        for api_version in ('v2', 'v1beta1'):
            with (
                self.subTest(api_version=api_version),
                tempfile.TemporaryDirectory() as directory,
            ):
                root = Path(directory)
                api = root / 'backend/api'
                api.mkdir(parents=True)
                generator = api / 'build_kfp_server_api_python_package.sh'
                shutil.copy(ROOT / 'backend/api' / generator.name, generator)
                shutil.copy(
                    ROOT / 'backend/api/download_openapi_generator.sh',
                    api / 'download_openapi_generator.sh',
                )
                (api / 'hack').mkdir()
                shutil.copy(
                    ROOT / 'backend/api/hack/generate_python_compat.py',
                    api / 'hack/generate_python_compat.py',
                )
                version_file = root / 'sdk/python/kfp/version.py'
                version_file.parent.mkdir(parents=True)
                (root / 'sdk/python/test').mkdir()
                version_file.write_text("__version__ = '2.17.0'\n")
                (root / 'VERSION').write_text('2.99.0\n')
                (root / 'LICENSE').write_text('test license\n')
                swagger = api / 'v2/swagger/kfp_api_single_file.swagger.json'
                swagger.parent.mkdir(parents=True)
                canonical_spec = json.dumps(
                    {
                        'paths': {
                            '/apis/v2/healthz': {},
                            '/apis/v2/runs/{run_id}': {},
                        },
                        'definitions': {'V2Run': {'type': 'object'}},
                    }
                )
                swagger.write_text(canonical_spec)
                fake_bin = root / 'bin'
                fake_bin.mkdir()
                bundled_jar = root / 'openapi-generator-cli-4.3.1.jar'
                bundled_jar.write_bytes(b'fixture generator')
                curl = fake_bin / 'curl'
                curl.write_text(
                    '#!/bin/sh\necho "unexpected Maven request" >&2\nexit 22\n'
                )
                curl.chmod(0o755)
                (fake_bin / 'sleep').symlink_to(shutil.which('true'))
                java = fake_bin / 'java'
                java.write_text(
                    f'#!{sys.executable}\n'
                    + textwrap.dedent("""\
                    import json
                    from pathlib import Path
                    import sys
                    args = sys.argv[1:]
                    assert args[0] == '-jar'
                    assert Path(args[1]).read_bytes() == b'fixture generator'
                    config = json.loads(Path(args[args.index('-c') + 1]).read_text())
                    spec = json.loads(Path(args[args.index('-i') + 1]).read_text())
                    assert set(spec['paths']) == {'/apis/v2beta1/healthz', '/apis/v2beta1/runs/{run_id}'}
                    assert spec['definitions'] == {'V2Run': {'type': 'object'}}
                    output = Path(args[args.index('-o') + 1])
                    models = output.joinpath(*config['packageName'].split('.'), 'models')
                    models.mkdir(parents=True)
                    (models / '__init__.py').touch()
                    (models / 'v2_run.py').write_text('class V2Run: pass\\n')
                    (output / 'test').mkdir()
                    (models.parent / '__init__.py').write_text(
                        '__version__ = ' + repr(config['packageVersion']) + '\\n')
                    (output / 'README.md').write_text(
                        '# kfp.server-api\\n## Requirements.\\n'
                        'Python 2.7\\npython setup.py install\\n## Getting Started\\n')
                    for name in ('setup.py', 'tox.ini', 'test-requirements.txt'):
                        (output / name).touch()
                """)
                )
                java.chmod(0o755)
                result = subprocess.run(
                    ['bash', '-e', str(generator)],
                    cwd=root,
                    env={
                        **os.environ,
                        'PATH': f'{fake_bin}{os.pathsep}{os.environ["PATH"]}',
                        'API_VERSION': api_version,
                        'TMPDIR': str(root),
                        'KFP_OPENAPI_GENERATOR_JAR': './' + bundled_jar.name,
                    },
                    capture_output=True,
                    text=True,
                    check=False,
                )
                output = api / api_version / 'python_http_client'
                self.assertEqual((root / 'VERSION').read_text(), '2.99.0\n')
                self.assertEqual(swagger.read_text(), canonical_spec)
                if api_version == 'v1beta1':
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn(
                        'Generate the canonical v2 API;', result.stderr
                    )
                    self.assertFalse(output.exists())
                    continue
                self.assertEqual(result.returncode, 0, result.stderr)
                initializer = root / 'sdk/python/kfp/server_api/__init__.py'
                self.assertIn(
                    'from kfp.version import __version__',
                    initializer.read_text(),
                )
                self.assertFalse((output / 'test').exists())
                self.assertFalse((output / 'pyproject.toml').exists())
                self.assertFalse((output / 'setup.py').exists())
                readme = (output / 'README.md').read_text()
                self.assertIn('python -m pip install kfp', readme)
                self.assertIn('Python 3.11 or later', readme)
                self.assertNotIn('setup.py install', readme)
                self.assertNotIn('Python 2.7', readme)


if __name__ == '__main__':
    unittest.main()
