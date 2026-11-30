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
"""Verify release client generation selects the bundled tool without Maven."""

import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

API = Path(__file__).resolve().parents[3] / 'backend/api'


class BundledOpenAPIGeneratorTest(unittest.TestCase):

    def test_release_clients_invoke_bundled_jar_offline(self):
        for version in ('v1beta1', 'v2beta1'):
            with self.subTest(
                    version=version), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp).resolve()
                api = root / 'backend/api'
                swagger = api / version / 'swagger'
                swagger.mkdir(parents=True)
                (swagger / 'kfp_api_single_file.swagger.json').write_text('{}')
                (root / 'VERSION').write_text('2.18.0')
                generator = api / 'build_kfp_server_api_python_package.sh'
                shutil.copyfile(API / generator.name, generator)
                jar = root / 'bundled.jar'
                jar.write_bytes(b'fixture')
                curl = root / 'curl'
                curl.write_text(
                    '#!/bin/sh\necho unexpected-download >&2\nexit 22\n')
                curl.chmod(0o755)
                java = root / 'java'
                java.write_text(
                    '#!/bin/sh\nprintf "%s\\n" "$1" "$2" > "$INVOCATION"\nexit 73\n'
                )
                java.chmod(0o755)
                invocation = root / 'invocation'
                result = subprocess.run(
                    ['bash', '-e', str(generator)],
                    cwd=root,
                    env={
                        **os.environ,
                        'PATH': f'{root}:{os.environ["PATH"]}',
                        'API_VERSION': version,
                        'KFP_OPENAPI_GENERATOR_JAR':
                            (jar.name if version == 'v1beta1' else str(jar)),
                        'INVOCATION': str(invocation),
                    },
                    text=True,
                    capture_output=True,
                    check=False,
                )
                self.assertEqual(result.returncode, 73, result.stderr)
                self.assertEqual(invocation.read_text().splitlines(),
                                 ['-jar', str(jar)])


if __name__ == '__main__':
    unittest.main()
