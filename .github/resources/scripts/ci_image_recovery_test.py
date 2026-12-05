# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0
"""Exercise the trusted artifact recovery controller with platform API fixtures."""

import subprocess
import unittest
from pathlib import Path


class ImageRecoveryTest(unittest.TestCase):
    def test_github_recovery_state_machine(self):
        subprocess.run(
            [
                'node',
                '--test',
                Path(__file__).with_name('ci_image_recovery_cases.cjs'),
            ],
            check=True,
        )
