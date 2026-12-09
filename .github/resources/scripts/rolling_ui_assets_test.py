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
"""Exercise the rolling UI asset checker against two multi-user builds."""

import functools
import subprocess
import sys
import tempfile
import threading
import unittest
from http.server import HTTPServer, SimpleHTTPRequestHandler
from pathlib import Path

CHECKER = (
    Path(__file__).resolve().parents[3]
    / 'frontend/scripts/check-rolling-ui-assets.py'
)


class RollingUIAssetsTest(unittest.TestCase):
    def test_multi_user_pods_compare_local_entry_assets(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for build in ('old', 'new'):
                pod = root / build
                pod.mkdir()
                (pod / 'index.html').write_text(
                    '<script src="/dashboard_lib.bundle.js"></script>'
                    '<script src="app.js"></script>'
                    '<link rel="stylesheet" href="app.css">'
                    '<link rel="modulepreload" href="module.js">'
                )
                for name in ('app.js', 'app.css', 'module.js'):
                    (pod / name).write_bytes(b'same build asset')
            handler = functools.partial(SimpleHTTPRequestHandler, directory=tmp)
            with HTTPServer(('127.0.0.1', 0), handler) as server:
                worker = threading.Thread(target=server.serve_forever)
                worker.start()
                try:
                    base = f'http://127.0.0.1:{server.server_port}'
                    command = [
                        sys.executable,
                        str(CHECKER),
                        base + '/old/',
                        base + '/new/',
                    ]
                    matched = subprocess.run(
                        command, capture_output=True, text=True
                    )
                    self.assertEqual(matched.returncode, 0, matched.stderr)
                    for name, contents, diagnostic in [
                        ('app.js', b'different', 'content differs'),
                        ('app.js', None, '404'),
                        ('app.css', b'different', 'content differs'),
                        ('module.js', b'different', 'content differs'),
                    ]:
                        with self.subTest(asset=name, diagnostic=diagnostic):
                            asset = root / 'new' / name
                            if contents is None:
                                asset.unlink()
                            else:
                                asset.write_bytes(contents)
                            failed = subprocess.run(
                                command, capture_output=True, text=True
                            )
                            self.assertNotEqual(failed.returncode, 0)
                            self.assertIn(f'/new/{name}', failed.stderr)
                            self.assertIn(diagnostic, failed.stderr)
                            asset.write_bytes(b'same build asset')
                finally:
                    server.shutdown()
                    worker.join()
