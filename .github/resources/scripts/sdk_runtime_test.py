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
"""Regression coverage for the SDK presubmit's runtime artifact selection."""

import json
import os
import subprocess
import sys
import tempfile
import textwrap
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().parents[3] / 'test/presubmit-tests-sdk.sh'


class SdkRuntimeTest(unittest.TestCase):
    def setUp(self) -> None:
        """Isolate the presubmit from actual builds and Docker-backed tests."""
        directory = tempfile.TemporaryDirectory(prefix="SDK wheel's ")
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.fake_bin = self.root / 'bin'
        self.fake_bin.mkdir()
        self.log = self.root / 'commands.jsonl'
        uv = self.fake_bin / 'uv'
        uv.write_text(
            f'#!{sys.executable}\n'
            + textwrap.dedent("""\
            import json
            import os
            from pathlib import Path
            import sys

            args = sys.argv[1:]
            phase = ('build' if args[0] == 'build' else
                     'runtime' if 'sdk/python/test/runtime' in args else 'suite')
            with open(os.environ['COMMAND_LOG'], 'a') as log:
                log.write(json.dumps({
                    'phase': phase,
                    'args': args,
                    'package': os.environ.get('KFP_PACKAGE_PATH'),
                }) + '\\n')
            if phase == os.environ['FAIL_PHASE']:
                sys.exit(23)
            if phase == 'build':
                output = Path(args[args.index('--out-dir') + 1])
                for index in range(int(os.environ['WHEEL_COUNT'])):
                    (output / f'kfp-{index}-py3-none-any.whl').touch()
        """)
        )
        uv.chmod(0o755)
        self.docker_log = self.root / 'docker.log'
        docker = self.fake_bin / 'docker'
        docker.write_text("""#!/bin/bash
echo "$*" >> "$DOCKER_LOG"
case "$1" in
  image)
    if [[ "$FAIL_PHASE" == "missing" ]]; then exit 1; fi
    if [[ "$FAIL_PHASE" == "cold" ]]; then
      [[ $(grep -c "^pull $3$" "$DOCKER_LOG") -ge 2 ]]
    fi ;;
  pull) exit 0 ;;
  info) exit 9 ;;
  *) exit 99 ;;
esac
""")
        docker.chmod(0o755)
        sleep = self.fake_bin / 'sleep'
        sleep.write_text('#!/bin/bash\nexit 0\n')
        sleep.chmod(0o755)
        timeout = self.fake_bin / 'timeout'
        timeout.write_text('#!/bin/bash\nshift\nexec "$@"\n')
        timeout.chmod(0o755)

    def run_presubmit(
        self,
        failure: str = '',
        wheel_count: int = 1,
        pull_number: str = '',
        source_ref: str = '',
    ) -> subprocess.CompletedProcess[str]:
        """Run the entrypoint and verify its temporary build is removed."""
        self.log.write_text('')
        self.docker_log.write_text('')
        result = subprocess.run(
            ['bash', str(SCRIPT)],
            cwd=self.root,
            env={
                **os.environ,
                'PATH': f'{self.fake_bin}{os.pathsep}{os.environ["PATH"]}',
                'DOCKER_LOG': str(self.docker_log),
                'COMMAND_LOG': str(self.log),
                'FAIL_PHASE': failure,
                'WHEEL_COUNT': str(wheel_count),
                'TMPDIR': str(self.root),
                'SETUP_ENV': 'false',
                'REPO_NAME': 'kubeflow/pipelines',
                'PULL_NUMBER': pull_number,
                'TEST_SOURCE_REF': source_ref,
                'PYTEST_PARALLEL_WORKERS': '2',
            },
            capture_output=True,
            text=True,
        )
        self.commands = [
            json.loads(line) for line in self.log.read_text().splitlines()
        ]
        build = self.commands[0]['args']
        self.assertEqual(build[:4], ['build', '--package', 'kfp', '--wheel'])
        self.output = Path(build[build.index('--out-dir') + 1])
        self.assertFalse(self.output.exists())
        return result

    def test_verify_images_before_parallel_tests(self) -> None:
        """A successful pull alone does not prove the image can be inspected."""
        result = self.run_presubmit(failure='cold')
        self.assertEqual(result.returncode, 0, result.stderr)
        calls = self.docker_log.read_text().splitlines()
        for image in [
            'python:3.11',
            'registry.access.redhat.com/ubi9/python-311:latest',
        ]:
            self.assertEqual(calls.count(f'pull {image}'), 2)
        self.assertIn('--dist=loadscope', self.commands[1]['args'])

    def test_missing_image_stops_before_pytest(self) -> None:
        result = self.run_presubmit(failure='missing')
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(len(self.commands), 1)
        self.assertEqual(self.docker_log.read_text().count('pull '), 3)

    def test_cached_images_and_failed_diagnostics_preserve_suite_failure(
        self,
    ) -> None:
        result = self.run_presubmit(failure='suite')
        self.assertEqual(result.returncode, 23)
        self.assertNotIn('pull ', self.docker_log.read_text())
        self.assertIn('info ', self.docker_log.read_text())

    def test_all_phases_install_the_single_checkout_wheel(self) -> None:
        """Avoid repeated Git clones/builds without changing test coverage."""
        for pull_number, source_ref in [('', ''), ('42', ''), ('', 'a' * 40)]:
            with self.subTest(pull_number=pull_number, source_ref=source_ref):
                result = self.run_presubmit(
                    pull_number=pull_number, source_ref=source_ref
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(
                    [command['phase'] for command in self.commands],
                    ['build', 'suite', 'runtime'],
                )
                self.assertEqual(
                    self.commands[1]['package'],
                    str(self.output / 'kfp-0-py3-none-any.whl'),
                )
                self.assertIn(
                    '--ignore=sdk/python/test/runtime', self.commands[1]['args']
                )
                self.assertNotIn('--cov-append', self.commands[1]['args'])
                self.assertEqual(
                    self.commands[2]['package'],
                    str(self.output / 'kfp-0-py3-none-any.whl'),
                )
                self.assertIn('--cov-append', self.commands[2]['args'])
                for command in self.commands[1:]:
                    self.assertEqual(
                        command['args'][:3], ['run', 'python', '-m']
                    )
                    self.assertIn('--cov=kfp', command['args'])
                    self.assertIn('regression', command['args'])
                    self.assertNotIn('-s', command['args'])
                    self.assertEqual(
                        command['args'][command['args'].index('-n') + 1], '2'
                    )

    def test_build_and_test_failures_stop_the_presubmit(self) -> None:
        """Propagate each failed phase and remove its build directory."""
        for failure, expected_phases in (
            ('build', ['build']),
            ('suite', ['build', 'suite']),
            ('runtime', ['build', 'suite', 'runtime']),
        ):
            with self.subTest(failure=failure):
                result = self.run_presubmit(failure=failure)
                self.assertEqual(result.returncode, 23, result.stderr)
                self.assertEqual(
                    [command['phase'] for command in self.commands],
                    expected_phases,
                )

    def test_missing_or_ambiguous_wheels_fail_before_testing(self) -> None:
        """Do not fall back to a published package after a bad build."""
        for wheel_count in (0, 2):
            with self.subTest(wheel_count=wheel_count):
                result = self.run_presubmit(wheel_count=wheel_count)
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertEqual(
                    [command['phase'] for command in self.commands], ['build']
                )
                self.assertIn(
                    'exactly one freshly built kfp wheel', result.stderr
                )


if __name__ == '__main__':
    unittest.main()
