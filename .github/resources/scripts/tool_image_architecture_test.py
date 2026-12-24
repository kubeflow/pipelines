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
"""Exercise Dockerfile tool installation without downloading or building."""

import os
import subprocess
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[3]
API_DOCKERFILE = ROOT / 'backend/api/Dockerfile'
RELEASE_DOCKERFILE = ROOT / 'release/Dockerfile.release'
STUBS = """
curl() { printf '%s\\n' "$@"; return "${CURL_EXIT_CODE:-0}"; }
chmod() { :; }
tar() { echo extracted; }
rm() { :; }
cd() { printf 'module=%s\\n' "$1"; }
go() { printf 'GOBIN=%s\\n' "$GOBIN"; printf '%s\\n' "$@"; return "${GO_EXIT_CODE:-0}"; }
jq() { echo v0.36.4; }
"""


def run_instruction(path, marker):
    instructions = path.read_text().replace('\\\n', '').splitlines()
    return next(
        line[4:]
        for line in instructions
        if line.startswith('RUN ') and marker in line
    )


class ToolImageArchitectureTest(unittest.TestCase):
    def run_build_instruction(
        self, path, marker, architecture, curl_exit_code=0, go_exit_code=0
    ):
        return subprocess.run(
            ['sh', '-c', STUBS + run_instruction(path, marker)],
            env={
                **os.environ,
                'TARGETARCH': architecture,
                'PROTOC_VERSION': '31.1',
                'CURL_EXIT_CODE': str(curl_exit_code),
                'GO_EXIT_CODE': str(go_exit_code),
            },
            capture_output=True,
            text=True,
            timeout=10,
        )

    def test_downloads_correct_assets_for_each_architecture(self):
        for arch, protoc_arch in (
            ('amd64', 'x86_64'),
            ('arm64', 'aarch_64'),
            ('ppc64le', 'ppcle_64'),
        ):
            downloads = (
                (
                    API_DOCKERFILE,
                    'protoc_arch=',
                    'protocolbuffers/protobuf/releases/download/v31.1/'
                    f'protoc-31.1-linux-{protoc_arch}.zip',
                ),
            )
            for path, marker, asset in downloads:
                with self.subTest(architecture=arch, marker=marker):
                    result = self.run_build_instruction(path, marker, arch)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertIn(
                        'https://github.com/' + asset,
                        result.stdout.splitlines(),
                    )

    def test_builds_swagger_from_locked_module_for_each_architecture(self):
        package = 'github.com/go-swagger/go-swagger/cmd/swagger'
        for arch in ('amd64', 'arm64'):
            with self.subTest(architecture=arch):
                result = self.run_build_instruction(
                    API_DOCKERFILE, package, arch
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(
                    result.stdout.splitlines(),
                    [
                        'module=/tmp/api-generator-tools',
                        'GOBIN=/usr/bin',
                        'install',
                        '-mod=readonly',
                        package,
                    ],
                )

    def test_swagger_build_failure_fails_build_instruction(self):
        result = self.run_build_instruction(
            API_DOCKERFILE,
            'github.com/go-swagger/go-swagger/cmd/swagger',
            'arm64',
            go_exit_code=42,
        )
        self.assertEqual(result.returncode, 42, result.stderr)

    def test_rejects_unsupported_architectures_before_download(self):
        for path, marker in (
            (API_DOCKERFILE, 'protoc_arch='),
            (RELEASE_DOCKERFILE, 'amd64|arm64'),
        ):
            for arch in ('', 's390x', 'arm'):
                with self.subTest(path=path, marker=marker, architecture=arch):
                    result = self.run_build_instruction(path, marker, arch)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn('Unsupported TARGETARCH:', result.stderr)
                    self.assertEqual(result.stdout, '')

    def test_download_failure_fails_build_instruction(self):
        result = self.run_build_instruction(
            API_DOCKERFILE, 'protoc_arch=', 'arm64', curl_exit_code=22
        )
        self.assertEqual(result.returncode, 22, result.stderr)

    def test_target_arch_is_declared_in_each_build_stage(self):
        for path in (API_DOCKERFILE, RELEASE_DOCKERFILE):
            with self.subTest(path=path):
                lines = path.read_text().splitlines()
                start = next(
                    i
                    for i, line in enumerate(lines)
                    if line.startswith('FROM ')
                )
                self.assertEqual(lines[start + 1], 'ARG TARGETARCH')


if __name__ == '__main__':
    unittest.main()
