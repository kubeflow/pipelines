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

from fnmatch import fnmatchcase
from pathlib import Path
from pathlib import PurePosixPath
import re
import unittest

import yaml

REPOSITORY_ROOT = Path(__file__).resolve().parents[3]
DEPENDABOT_PATH = REPOSITORY_ROOT / '.github/dependabot.yml'
CI_SCRIPTS_WORKFLOW_PATH = (
    REPOSITORY_ROOT / '.github/workflows/ci-scripts-tests.yml')
GENERATED_PYTHON_CLIENTS = {
    '/backend/api/v1beta1/python_http_client',
    '/backend/api/v2beta1/python_http_client',
}


def repository_directory(path: Path) -> str:
    relative_directory = path.parent.relative_to(REPOSITORY_ROOT).as_posix()
    return '/' if relative_directory == '.' else f'/{relative_directory}'


def matches_dependabot_directory(directory: str, pattern: str) -> bool:
    # Dependabot defines **/* as the current directory and all descendants.
    if pattern == '**/*':
        return True
    return PurePosixPath(directory).match(pattern)


class DependabotConfigTest(unittest.TestCase):

    @classmethod
    def setUpClass(cls):
        cls.config = DEPENDABOT_PATH.read_text(encoding='utf-8')
        cls.ci_scripts_workflow = CI_SCRIPTS_WORKFLOW_PATH.read_text(
            encoding='utf-8')

    def test_third_party_images_are_unquoted_for_dependabot(self):
        # Dependabot parses quoted images but cannot rewrite them in YAML.
        root = REPOSITORY_ROOT / 'manifests/kustomize/third-party'
        quoted_image = re.compile(
            r"""^\s*(?:-\s+)?image:\s+["']""", re.MULTILINE
        )
        for manifest in root.rglob('*'):
            if manifest.suffix in {'.yaml', '.yml'}:
                with self.subTest(manifest=manifest.relative_to(root)):
                    self.assertIsNone(
                        quoted_image.search(
                            manifest.read_text(encoding='utf-8')
                        )
                    )

    def test_projects_select_compatible_updater_python(self):
        projects = {
            '/backend': '3.11',
            '/backend/metadata_writer': '3.11',
            '/sdk/python': '3.11',
            '/kubernetes_platform/python': '3.11',
        }
        # Hosted updater 8786cc385190 uses pyenv v2.6.16. Newer patch
        # names are silently ignored, even when newer runtimes are bundled.
        # Keep this catalog bound tied to the hosted image (see CI guide).
        supported_patch_limits = {'3.11': 14}
        for directory, minor in projects.items():
            with self.subTest(directory=directory):
                self.assertIn(directory, self.configured_directories('pip'))
                path = REPOSITORY_ROOT / directory.lstrip(
                    '/') / '.python-version'
                self.assertTrue(path.is_file(),
                                'Declare the updater interpreter')
                # Dependabot validates this against pyenv install --list, which
                # lists full patch versions rather than bare minor versions.
                self.assertRegex(path.read_text().strip(),
                                 rf'^{re.escape(minor)}\.\d+$')
                version = path.read_text().strip()
                self.assertIn(
                    version, {
                        f'{minor}.{patch}'
                        for patch in range(supported_patch_limits[minor] + 1)
                    }, 'Selector is absent from the hosted pyenv catalog; '
                    'Dependabot would ignore it and use a newer interpreter.')
                self.assertTrue(
                    any(
                        fnmatchcase(
                            str(path.relative_to(REPOSITORY_ROOT)), pattern)
                        for pattern in yaml.safe_load(self.ci_scripts_workflow)
                        [True]['pull_request']['paths']),
                    'Interpreter changes must run the configuration regression')

    def test_release_python_compatibility_ignores_are_preserved(self):
        for pip in self.ecosystem_updates('pip'):
            with self.subTest(directories=pip['directories']):
                self.assertIn({'dependency-name': 'ml-metadata'},
                              pip.get('ignore', []))
                self.assertIn(
                    {
                        'dependency-name': 'protobuf',
                        'versions': ['>=7']
                    }, pip.get('ignore', []))

    def test_pip_jobs_are_bounded_and_disjoint(self):
        jobs = self.ecosystem_updates('pip')
        self.assertGreater(
            len(jobs), 1,
            'Split the pip job before it reaches the hosted timeout')
        directories = []
        group_names = []
        for job in jobs:
            self.assertLessEqual(len(job['directories']), 7)
            self.assertGreater(job['open-pull-requests-limit'], 0)
            self.assertNotIn('allow', job)
            self.assertNotIn('exclude-paths', job)
            group_names.extend(job['groups'])
            self.assertEqual(
                list(job['groups'].values()), [{
                    'group-by': 'dependency-name'
                }])
            directories.extend(job['directories'])
        self.assertEqual(len(group_names), len(set(group_names)))
        self.assertEqual(len(directories), 18)
        self.assertEqual(len(directories), len(set(directories)))
        self.assertEqual(
            sum(job['open-pull-requests-limit'] for job in jobs), 10)
        for parent, child in (
            ('/backend', '/backend/metadata_writer'),
            ('/docs', '/docs/sdk'),
            ('/kubernetes_platform/python', '/kubernetes_platform/python/docs'),
        ):
            owner = next(job for job in jobs if parent in job['directories'])
            self.assertIn(child, owner['directories'])

    def test_pip_compile_headers_do_not_require_eol_updater_python(self):
        # Dependabot's PythonRequirementParser prioritizes this exact header
        # over setup.py's python_requires. One unsupported version aborts the
        # entire multi-directory update job before dependency resolution.
        marker = re.compile(
            r'^# This file is autogenerated by pip-compile with [pP]ython '
            r'(\d+\.\d+)$', re.MULTILINE)
        for directory in self.configured_directories('pip'):
            for path in (REPOSITORY_ROOT / directory.lstrip('/')).glob('*.txt'):
                for version in marker.findall(path.read_text(encoding='utf-8')):
                    with self.subTest(path=str(path), version=version):
                        self.assertGreaterEqual(
                            tuple(map(int, version.split('.'))), (3, 10),
                            'Regenerate with universal uv resolution for Python '
                            '3.9; do not raise the package support minimum.')

    def update_blocks(self) -> list[tuple[str, str]]:
        return re.findall(
            r'^  - package-ecosystem: (\S+)\n'
            r'(.*?)(?=^  - package-ecosystem:|\Z)',
            self.config,
            flags=re.MULTILINE | re.DOTALL,
        )

    def ecosystem_updates(self, ecosystem):
        return [
            update for update in yaml.safe_load(self.config)['updates']
            if update['package-ecosystem'] == ecosystem
        ]

    def configured_directories(self, ecosystem: str) -> set[str]:
        directories = set()
        for update in self.ecosystem_updates(ecosystem):
            directories.update(
                update.get('directories', [update.get('directory')]))
        self.assertNotIn(None, directories)
        return directories

    def configured_labels(self, ecosystem: str, block: str) -> list[str]:
        label_keys = re.findall(
            r'^    (?:labels|[\'\"]labels[\'\"])\s*:',
            block,
            flags=re.MULTILINE,
        )
        self.assertEqual(
            len(label_keys),
            1,
            f'expected exactly one labels key for ecosystem {ecosystem}',
        )
        label_blocks = re.findall(
            r'^    labels:\n((?:      - "[^"]+"\n)+)',
            block,
            flags=re.MULTILINE,
        )
        self.assertEqual(
            len(label_blocks),
            1,
            f'expected exactly one labels block for ecosystem {ecosystem}',
        )
        return re.findall(r'^      - "([^"]+)"$', label_blocks[0], re.MULTILINE)

    def test_all_supported_repository_ecosystems_are_configured(self):
        configured_ecosystems = [
            ecosystem for ecosystem, _ in self.update_blocks()
        ]

        self.assertCountEqual(
            set(configured_ecosystems),
            ('gomod', 'docker', 'npm', 'pip', 'github-actions', 'pre-commit'))
        self.assertEqual(
            len([
                ecosystem for ecosystem in configured_ecosystems
                if ecosystem != 'pip'
            ]), 5)

    def test_version_and_security_updates_start_held_with_defaults_preserved(
            self):
        ecosystem_labels = {
            'gomod': 'go',
            'docker': 'docker',
            'npm': 'javascript',
            'pip': 'python',
            'github-actions': 'github_actions',
            'pre-commit': 'pre_commit',
        }

        for ecosystem, block in self.update_blocks():
            ecosystem_label = ecosystem_labels[ecosystem]
            with self.subTest(ecosystem=ecosystem, block=block):
                self.assertNotRegex(
                    block,
                    r'(?m)^    (?:target-branch|[\'\"]target-branch[\'\"])\s*:',
                )
                self.assertEqual(
                    self.configured_labels(ecosystem, block),
                    ['dependencies', ecosystem_label, 'do-not-merge/hold'],
                )

    def test_argo_updates_remain_visible_outside_bulk_go_group(self):
        config = yaml.safe_load(self.config)
        gomod = next(update for update in config['updates']
                     if update['package-ecosystem'] == 'gomod')
        bulk = gomod['groups']['go-minor-and-patch']

        def grouped(dependency):
            return (any(
                fnmatchcase(dependency, pattern)
                for pattern in bulk['patterns']) and not any(
                    fnmatchcase(dependency, pattern)
                    for pattern in bulk.get('exclude-patterns', [])))

        for dependency in ('github.com/argoproj/argo-workflows/v3',
                           'github.com/argoproj/argo-workflows/v4'):
            with self.subTest(dependency=dependency):
                self.assertFalse(grouped(dependency))
                self.assertFalse(
                    any(
                        fnmatchcase(dependency, rule['dependency-name'])
                        for rule in gomod.get('ignore', [])))
        self.assertNotIn('allow', gomod)
        self.assertTrue(grouped('github.com/stretchr/testify'))

    def test_all_go_modules_are_covered(self):
        module_directories = {
            repository_directory(path)
            for path in REPOSITORY_ROOT.rglob('go.mod')
        }

        configured_directories = self.configured_directories('gomod')
        self.assertEqual(configured_directories, {'**/*'})
        self.assertTrue(module_directories)
        self.assertTrue(
            all(
                any(
                    matches_dependabot_directory(module_directory, pattern)
                    for pattern in configured_directories)
                for module_directory in module_directories))

    def test_all_npm_projects_are_covered(self):
        npm_directories = {
            repository_directory(path)
            for path in REPOSITORY_ROOT.rglob('package.json')
            if 'node_modules' not in path.parts
        }

        configured_directories = self.configured_directories('npm')
        self.assertEqual(configured_directories, {'**/*'})
        self.assertTrue(npm_directories)
        self.assertTrue(
            all(
                any(
                    matches_dependabot_directory(npm_directory, pattern)
                    for pattern in configured_directories)
                for npm_directory in npm_directories))

    def test_all_maintained_python_projects_are_covered(self):
        python_manifests = set(REPOSITORY_ROOT.rglob('setup.py'))
        python_manifests.update(REPOSITORY_ROOT.rglob('pyproject.toml'))
        python_manifests.update(REPOSITORY_ROOT.rglob('requirements*.txt'))
        python_directories = {
            repository_directory(path)
            for path in python_manifests
            if repository_directory(path) not in GENERATED_PYTHON_CLIENTS
        }

        self.assertEqual(self.configured_directories('pip'), python_directories)

    def test_workflows_and_reusable_actions_are_covered(self):
        configured_directories = self.configured_directories('github-actions')
        self.assertIn('/', configured_directories)
        action_directories = {
            repository_directory(path)
            for path in (REPOSITORY_ROOT /
                         '.github/actions').rglob('action.y*ml')
        }

        self.assertTrue(action_directories)
        self.assertTrue(
            all(
                any(
                    matches_dependabot_directory(action_directory,
                                                 configured_directory)
                    for configured_directory in configured_directories
                    if configured_directory != '/')
                for action_directory in action_directories))

    def test_pre_commit_configuration_is_covered(self):
        self.assertTrue((REPOSITORY_ROOT / '.pre-commit-config.yaml').is_file())
        self.assertEqual(self.configured_directories('pre-commit'), {'/'})

    def test_new_ecosystems_use_bounded_weekly_updates(self):
        for ecosystem in ('npm', 'pip', 'github-actions', 'pre-commit'):
            updates = self.ecosystem_updates(ecosystem)
            self.assertEqual(
                sum(update['open-pull-requests-limit'] for update in updates),
                10)
            for update in updates:
                with self.subTest(ecosystem=ecosystem, update=update):
                    self.assertEqual(update['schedule']['interval'], 'weekly')
                    self.assertEqual(update['commit-message']['prefix'],
                                     'chore(deps)')

    def test_config_changes_run_ci_script_tests(self):
        self.assertIn("      - '.github/dependabot.yml'",
                      self.ci_scripts_workflow)
        for manifest_pattern in (
                '**/go.mod',
                '**/package.json',
                '**/requirements*.txt',
                '**/setup.py',
                '**/pyproject.toml',
                '**/action.yml',
                '**/action.yaml',
                '.pre-commit-config.yaml',
        ):
            with self.subTest(manifest_pattern=manifest_pattern):
                self.assertIn(f"      - '{manifest_pattern}'",
                              self.ci_scripts_workflow)


if __name__ == '__main__':
    unittest.main()
