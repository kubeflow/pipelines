# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

import yaml

SELECTOR = Path(__file__).with_name('profile-upgrade-source.jq')


class ProfileUpgradeSourceTest(unittest.TestCase):

    def select(self, target, *pages):
        return subprocess.run(
            ['jq', '-ser', '--arg', 'target', target, '-f',
             str(SELECTOR)],
            input='\n'.join(json.dumps(page) for page in pages),
            text=True,
            capture_output=True)

    def test_selects_latest_published_patch_across_pages(self):
        stable = {'draft': False, 'prerelease': False}
        first = [
            dict(stable, tag_name='2.18.12', draft=True),
            dict(stable, tag_name='2.18.11', prerelease=True),
            dict(stable, tag_name='2.18.13-rc.1'),
            dict(stable, tag_name='sdk-2.18.14'),
            dict(stable, tag_name='2.19.0'),
            dict(stable, tag_name='2.18.9'),
        ]
        second = [dict(stable, tag_name='2.18.10')]
        for target, expected in [('', '2.18.10'), ('candidate', '2.18.10'),
                                 ('2.18.10', '2.18.9'),
                                 ('2.18.10-rc.1', '2.18.9')]:
            with self.subTest(target=target):
                result = self.select(target, first, second)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.strip(), expected)

    def test_requires_an_older_published_patch(self):
        candidate = {'tag_name': '2.18.2', 'draft': False, 'prerelease': False}
        result = self.select('2.18.2', [candidate])
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('No eligible published 2.18 patch', result.stderr)


class ProfilePipelineFixtureTest(unittest.TestCase):

    def test_action_provisions_yaml_for_fixture_interpreter(self):
        action = SELECTOR.resolve(
        ).parents[2] / 'actions/profile-upgrade/action.yml'
        steps = yaml.safe_load(action.read_text())['runs']['steps']
        setup = next(
            i for i, step in enumerate(steps)
            if step.get('uses', '').startswith('actions/setup-python@'))
        render = next(i for i, step in enumerate(steps)
                      if 'prepare-profile-run.sh' in step.get('run', ''))
        self.assertTrue(
            any('python3 -m pip install' in step.get('run', '') and
                'PyYAML==' in step['run'] for step in steps[setup + 1:render]))

    def test_prepare_renders_pipeline_without_runner_yq(self):
        root = SELECTOR.resolve().parents[3]
        with tempfile.TemporaryDirectory() as directory:
            temp = Path(directory)
            # Supply only the runner tools needed for fixture preparation.
            for tool in ('bash', 'jq'):
                (temp / tool).symlink_to(shutil.which(tool))
            commands = {
                'python3': 'exec "$TEST_PYTHON" "$@"',
                'kubectl': 'case "$1 $2" in\n'
                           '  "get profile") echo owner@example.com ;;\n'
                           '  "create -f") echo profile-run-reader-1 ;;\n'
                           'esac',
                'curl': 'echo 200',
            }
            for tool, command in commands.items():
                executable = temp / tool
                executable.write_text('#!/bin/sh\n' + command + '\n')
                executable.chmod(0o755)

            pipeline = temp / 'pipeline.yaml'
            result = subprocess.run([
                'bash', 'test/frontend-integration-test/prepare-profile-run.sh'
            ],
                                    cwd=root,
                                    env=dict(
                                        os.environ,
                                        PATH=directory,
                                        TEST_PYTHON=sys.executable,
                                        PROFILE_PIPELINE_FILE=str(pipeline),
                                        GITHUB_OUTPUT=str(temp / 'output')),
                                    text=True,
                                    capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            spec = json.loads(pipeline.read_text())
            self.assertEqual(spec['pipelineInfo']['name'],
                             'containerized-two-step-pipeline')
            container = spec['deploymentSpec']['executors']['exec-component1'][
                'container']
            self.assertIn("{{$.inputs.parameters['score']}}", container['args'])
            producer = root / 'test/frontend-integration-test/profile-upgrade-output.py'
            self.assertEqual(
                container['command'],
                ['python3', '-c', producer.read_text()])
