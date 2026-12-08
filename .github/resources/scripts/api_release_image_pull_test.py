#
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
"""Exercise image acquisition through the SDK generation Make target."""

import os
from pathlib import Path
import subprocess
import tempfile
import unittest

API_DIR = Path(__file__).resolve().parents[3] / 'backend/api'
IMAGE = 'example.invalid/release:fixture'


class ReleaseImagePullTest(unittest.TestCase):

    def generate(self, *, cached=False, pull_failures=0, run_status=0):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            if cached:
                (root / 'cached').touch()
            engine = root / 'test-engine'
            engine.write_text("""#!/bin/sh
case "$1" in
    image)
        test "$2" = inspect && test "$3" = "$IMAGE" || exit 99
        test -f "$STATE/cached" ;;
    pull)
        test "$2" = "$IMAGE" || exit 99
        echo pull >> "$STATE/events"
        if [ "$(wc -l < "$STATE/events")" -le "$FAILURES" ]; then
            echo "registry EOF" >&2
            exit 1
        fi
        touch "$STATE/cached" ;;
    run)
        echo run >> "$STATE/events"
        test -f "$STATE/cached" || { echo "registry EOF" >&2; exit 125; }
        exit "$RUN_STATUS" ;;
    *) exit 99 ;;
esac
""")
            engine.chmod(0o755)
            sleep = root / 'sleep'
            sleep.write_text('#!/bin/sh\nexit 0\n')
            sleep.chmod(0o755)
            result = subprocess.run(
                [
                    'make',
                    'generate-kfp-server-api-package',
                    'USE_PREBUILT_IMAGE=true',
                    f'CONTAINER_ENGINE={engine}',
                    f'RELEASE_IMAGE={IMAGE}',
                ],
                cwd=API_DIR,
                env={
                    **os.environ,
                    'PATH': f'{root}:{os.environ["PATH"]}',
                    'STATE': directory,
                    'IMAGE': IMAGE,
                    'FAILURES': str(pull_failures),
                    'RUN_STATUS': str(run_status),
                },
                capture_output=True,
                text=True,
                check=False,
            )
            return result, (root / 'events').read_text().splitlines()

    def test_missing_image_retries_pull_before_generation(self):
        result, events = self.generate(pull_failures=1)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(events, ['pull', 'pull', 'run'])

    def test_failed_pull_stops_before_generation(self):
        result, events = self.generate(pull_failures=4)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(events, ['pull'] * 3)

    def test_cached_image_runs_once_even_if_generation_fails(self):
        result, events = self.generate(cached=True, run_status=42)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(events, ['run'])


if __name__ == '__main__':
    unittest.main()
