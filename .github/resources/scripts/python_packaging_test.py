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

import fnmatch
from pathlib import Path
import re
import shlex
import unittest

from packaging.requirements import Requirement
from packaging.version import Version
import yaml

ROOT = Path(__file__).resolve().parents[3]


class PythonPackagingTest(unittest.TestCase):

    def test_backend_python_images_match_compiled_requirements(self):
        backend = ROOT / 'backend'
        for dockerfile, requirements in (
            ('Dockerfile', 'requirements.txt'),
            ('Dockerfile.tensorboard', 'src/tensorboard/requirements.txt'),
            ('Dockerfile.visualization',
             'src/apiserver/visualization/requirements.txt'),
            ('metadata_writer/Dockerfile', 'metadata_writer/requirements.txt'),
        ):
            with self.subTest(dockerfile=dockerfile):
                lock = (backend / requirements).read_text()
                version = re.search(r'--python-version (\d+\.\d+)', lock)
                self.assertIsNotNone(version)
                self.assertIn(f'FROM python:{version.group(1)}-',
                              (backend / dockerfile).read_text())

    def test_runtime_asn1_and_tornado_security_floors(self):
        for relative in ('backend', 'backend/src/apiserver/visualization',
                         'backend/src/tensorboard'):
            lines = (ROOT / relative /
                     'requirements.txt').read_text().splitlines()
            pins = {
                line.split('==')[0]: line.split('==')[1].split()[0]
                for line in lines
                if '==' in line and not line.startswith((' ', '#'))
            }
            with self.subTest(runtime=relative):
                self.assertGreaterEqual(
                    Version(pins['pyasn1']), Version('0.6.5'))
                if 'tornado' in pins:
                    self.assertGreaterEqual(
                        Version(pins['tornado']), Version('6.6'))

    def test_visualization_mistune_dos_security_floor(self):
        directory = ROOT / 'backend/src/apiserver/visualization'
        specifiers = {}
        for filename in ('requirements.in', 'requirements.txt'):
            requirements = [
                Requirement(line)
                for line in (directory / filename).read_text().splitlines()
                if line.startswith('mistune')
            ]
            self.assertEqual(len(requirements), 1, filename)
            specifiers[filename] = requirements[0].specifier

        declared = specifiers['requirements.in']
        floor = Version('3.3.4')
        self.assertTrue(
            any(
                bound.operator in ('>=', '>', '==',
                                   '~=') and Version(bound.version) >= floor
                for bound in declared),
            f'Mistune must require {floor} or newer: {declared}')
        pin, = specifiers['requirements.txt']
        self.assertEqual(pin.operator, '==')
        locked = Version(pin.version)
        self.assertGreaterEqual(locked, floor)
        self.assertIn(locked, declared)

    def test_artifact_preview_torch_platform_wheels(self) -> None:
        lines = (ROOT / 'samples/core/artifact_previews/requirements.txt'
                ).read_text().splitlines()
        self.assertIn('--extra-index-url https://download.pytorch.org/whl/cpu',
                      lines)
        requirements = [
            Requirement(line) for line in lines if line.startswith('torch==')
        ]
        versions = {}
        for platform in ('linux', 'darwin', 'win32'):
            with self.subTest(platform=platform):
                selected = [
                    r for r in requirements if not r.marker or
                    r.marker.evaluate({'sys_platform': platform})
                ]
                self.assertEqual(len(selected), 1)
                versions[platform] = next(iter(selected[0].specifier)).version
                if platform in ('linux', 'win32'):
                    self.assertTrue(versions[platform].endswith('+cpu'))
                else:
                    self.assertNotIn('+', versions[platform])
        self.assertEqual(versions['linux'].removesuffix('+cpu'),
                         versions['darwin'])
        self.assertEqual(versions['linux'], versions['win32'])

    def test_docs_requirements_are_independent_of_checkout_paths(self) -> None:
        # Dependabot evaluates /docs without the repository-root SDK checkout.
        for line in (ROOT / 'docs/requirements.txt').read_text().splitlines():
            if line.strip() and not line.startswith('#'):
                with self.subTest(requirement=line):
                    Requirement(line)

    def test_readthedocs_installs_checkout_sdk(self) -> None:
        config = yaml.safe_load((ROOT / '.readthedocs.yml').read_text())
        self.assertIn({
            'method': 'pip',
            'path': 'sdk/python'
        }, config['python']['install'])

    def test_docs_resolve_unpublished_server_api_with_source_sdk(self) -> None:
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/docs.yml').read_text())
        for name in ('build', 'linkcheck'):
            with self.subTest(job=name):
                steps = workflow['jobs'][name]['steps']
                install = next(
                    i for i, step in enumerate(steps)
                    if 'docs/requirements.txt' in step.get('run', ''))
                self.assertTrue(
                    any(
                        step.get('uses') == './.github/actions/protobuf'
                        for step in steps[:install]))
                args = shlex.split(steps[install]['run'])
                self.assertIn('./backend/api/v2beta1/python_http_client', args)
                self.assertIn('./sdk/python', args)
                self.assertNotIn('--no-deps', args)

    def test_sdk_client_installs_companion_before_pinned_requirements(
            self) -> None:
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/kfp-sdk-client-tests.yml').read_text())
        steps = workflow['jobs']['sdk-client-tests']['steps']
        resolve = next(
            i for i, step in enumerate(steps)
            if '-r sdk/python/requirements.txt' in step.get('run', ''))
        local_api_installs = [
            i for i, step in enumerate(steps) if step.get('working-directory')
            == 'backend/api/v2beta1/python_http_client' and
            'pip install dist/*.whl' in step.get('run', '')
        ]
        self.assertTrue(local_api_installs, 'No local server API installation')
        self.assertLess(min(local_api_installs), resolve)

    def test_dra_host_and_component_image_receive_unpublished_companions(
            self) -> None:
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/e2e-test.yml').read_text())
        steps = [
            step for job in workflow['jobs'].values()
            for step in job.get('steps', [])
        ]
        build = next(step['run']
                     for step in steps
                     if 'dra-component-build' in step.get('run', ''))
        commands = [
            shlex.split(line, comments=True)
            for line in build.replace('\\\n', ' ').splitlines()
            if line.strip()
        ]
        sdk_install = next(args for args in commands
                           if args[:4] == ['python', '-m', 'pip', 'install'] and
                           'sdk/python' in args)
        api = 'backend/api/v2beta1/python_http_client'
        self.assertIn(api, sdk_install)
        component_build = next(
            args for args in commands if 'kfp' in args and 'component' in args)
        extras = [
            component_build[i + 1]
            for i, arg in enumerate(component_build)
            if arg == '--additional-package-path'
        ]
        for path in ('api/v2alpha1/python', api, 'kubernetes_platform/python'):
            self.assertIn('${GITHUB_WORKSPACE}/' + path, extras)

    def test_package_setup_workflows_trigger_regression_checks(self) -> None:
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/ci-scripts-tests.yml').read_text())
        paths = workflow[True]['pull_request']['paths']
        for changed in ('VERSION', '.github/workflows/docs.yml',
                        '.github/workflows/kfp-sdk-client-tests.yml',
                        '.github/workflows/e2e-test.yml'):
            with self.subTest(changed=changed):
                self.assertTrue(
                    any(
                        fnmatch.fnmatchcase(changed, pattern)
                        for pattern in paths))

    def test_google_api_core_keeps_python39_and_updates_newer_python(
            self) -> None:
        for path in ('sdk/python/requirements.in',
                     'sdk/python/requirements.txt',
                     'kubernetes_platform/python/requirements.in',
                     'kubernetes_platform/python/requirements.txt'):
            requirements = [
                Requirement(line)
                for line in (ROOT / path).read_text().splitlines()
                if line.startswith('google-api-core')
            ]
            for version, expected in (('3.9', '2.30.3'), ('3.13', '2.45.0')):
                with self.subTest(path=path, python=version):
                    selected = [
                        r for r in requirements
                        if not r.marker or r.marker.evaluate({
                            'python_version': version,
                            'python_full_version': version + '.0'
                        })
                    ]
                    self.assertEqual(len(selected), 1)
                    self.assertIn(expected, selected[0].specifier)
                    if version == '3.13':
                        self.assertNotIn('2.28.1', selected[0].specifier)

    def test_release_locks_cover_supported_python_and_windows(self) -> None:
        for directory in ('sdk/python', 'kubernetes_platform/python'):
            source = [
                Requirement(line)
                for line in (ROOT / directory /
                             'requirements.in').read_text().splitlines()
                if line and not line.startswith('#')
            ]
            lock = [
                Requirement(line)
                for line in (ROOT / directory /
                             'requirements.txt').read_text().splitlines()
                if line and not line.startswith(('#', ' '))
            ]
            for python in ('3.9', '3.13'):
                for platform in ('linux', 'win32'):
                    environment = {
                        'python_version': python,
                        'python_full_version': python + '.0',
                        'sys_platform': platform
                    }
                    selected = {
                        r.name.lower(): r
                        for r in lock
                        if not r.marker or r.marker.evaluate(environment)
                    }
                    with self.subTest(
                            directory=directory, python=python,
                            platform=platform):
                        for requirement in source:
                            if requirement.marker and not requirement.marker.evaluate(
                                    environment):
                                continue
                            self.assertIn(requirement.name.lower(), selected)
                            pinned = selected[requirement.name.lower()]
                            version = next(iter(pinned.specifier)).version
                            self.assertIn(version, requirement.specifier)
                        if platform == 'win32':
                            self.assertIn('colorama', selected)

    def test_sphinx9_documentation_uses_python313(self) -> None:
        for path in ('.readthedocs.yml',
                     'kubernetes_platform/python/docs/.readthedocs.yml'):
            config = yaml.safe_load((ROOT / path).read_text())
            self.assertEqual(config['build']['tools']['python'], '3.13')
        for name in ('docs.yml', 'readthedocs-builds.yml'):
            workflow = yaml.safe_load(
                (ROOT / '.github/workflows' / name).read_text())
            for job in workflow['jobs'].values():
                for step in job.get('steps', []):
                    if step.get('uses'
                               ) == './.github/actions/setup-python-pip-cache':
                        self.assertEqual(step['with']['python-version'], '3.13')

    def test_readthedocs_bounds_font_download_concurrency(self) -> None:
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/readthedocs-builds.yml').read_text())
        job = workflow['jobs']['test-readthedocs-builds']
        variable = 'SPHINX_IMMATERIAL_FONT_FETCH_MAX_WORKERS'
        environment = job.get('env', {})
        self.assertEqual(int(environment.get(variable, 128)), 4)
        self.assertFalse(job.get('continue-on-error', False))
        builds = [
            step for step in job['steps']
            if step['name'] in ('Build KFP SDK Docs',
                                'Build KFP Kubernetes SDK Docs')
        ]
        self.assertEqual(len(builds), 2)
        for step in builds:
            with self.subTest(step=step['name']):
                effective = {**environment, **step.get('env', {})}
                self.assertEqual(int(effective[variable]), 4)
                self.assertEqual(step['run'].strip(),
                                 'sphinx-build -b html . _build/html')
                self.assertFalse(step.get('continue-on-error', False))


if __name__ == '__main__':
    unittest.main()
