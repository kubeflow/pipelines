#!/usr/bin/env python3
# Copyright 2026 The Kubeflow Authors
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
# http://www.apache.org/licenses/LICENSE-2.0
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
"""Test the observer with read-only GitHub fixtures."""

import subprocess
import unittest
from pathlib import Path

import yaml

SCRIPTS = Path(__file__).resolve().parent


class QueueFailureObserverTest(unittest.TestCase):
    def test_observation_only(self) -> None:
        workflow = SCRIPTS.parents[1] / 'workflows/queue-failure-observer.yml'
        config = yaml.safe_load(workflow.read_text())
        self.assertEqual(config['permissions'], {})
        self.assertEqual(set(config['jobs']), {'observe'})
        job = config['jobs']['observe']
        self.assertEqual(
            job['permissions'],
            {'contents': 'read', 'actions': 'read', 'checks': 'read'},
        )
        self.assertEqual(
            job['steps'][0]['with']['ref'], '${{ github.workflow_sha }}'
        )
        self.assertFalse(job['steps'][0]['with']['persist-credentials'])

    def test_observation_contract(self) -> None:
        subprocess.run(
            ['node', 'queue_failure_observer_cases.cjs'],
            cwd=SCRIPTS,
            check=True,
        )
