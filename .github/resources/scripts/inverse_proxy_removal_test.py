# Copyright 2026 The Kubeflow Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import json
import os
import re
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

import argo_manifest_artifacts as argo
import arm64_smoke
import sync_argo_versions as pins
import yaml

ROOT = Path(__file__).resolve().parents[3]


def stage_manifests(root: Path) -> None:
    """Use one checksummed Argo module for every render in this test."""
    for name in ('go.mod', 'go.sum'):
        shutil.copyfile(ROOT / name, root / name)
    module, version = pins._module_metadata((root / 'go.mod').read_text())
    if version != pins._read_version(ROOT / pins.VERSION_PATH):
        raise ValueError('Argo manifest and module versions must match')
    if not pins._has_module_sums(
        (root / 'go.sum').read_text(), module, version
    ):
        raise ValueError('Missing pinned Argo module checksums in go.sum')
    output = subprocess.check_output(
        [
            'go',
            'mod',
            'download',
            '-json',
            f'-modfile={root / "go.mod"}',
            f'{module}@{version}',
        ],
        cwd=ROOT,
        env={**os.environ, 'GOWORK': 'off'},
        timeout=120,
    )
    source = Path(json.loads(output)['Dir'])
    for tree in ('manifests/kustomize', 'test/manifests/dev'):
        shutil.copytree(ROOT / tree, root / tree)

    vendor = root / pins.MANIFEST_ROOT / '.ci-argo'
    paths = {}
    for path in argo.UPSTREAM_PATHS:
        shutil.copytree(source / path, vendor / path)
        paths[f'{argo.UPSTREAM}/{path}?ref={version}'] = vendor / path
    for relative, expected in pins.MANIFEST_REFS:
        manifest = root / relative
        config = yaml.safe_load(manifest.read_text())
        resources = config['resources']
        count = 0
        for index, resource in enumerate(resources):
            url = re.sub(r'&timeout=[0-9]+s$', '', resource)
            if url in paths:
                resources[index] = os.path.relpath(paths[url], manifest.parent)
                count += 1
        if count != expected:
            raise ValueError(f'Check pinned Argo resources in {relative}')
        manifest.write_text(yaml.safe_dump(config, sort_keys=False))


class PublicationTests(unittest.TestCase):
    def test_master_and_release_publish_only_supported_runtime_images(self):
        for line in ('master', 'release'):
            with self.subTest(line=line):
                workflow = ROOT / f'.github/workflows/image-builds-{line}.yml'
                jobs = yaml.safe_load(workflow.read_text())['jobs']
                matrix = jobs[f'build-images-for-{line}']['strategy']['matrix']
                self.assertEqual(
                    {image['name'] for image in matrix['image']},
                    arm64_smoke.IMAGES,
                )
                self.assertNotIn('exclude', matrix)
                self.assertEqual(
                    {arch['platform'] for arch in matrix['arch']},
                    {'linux/amd64', 'linux/arm64'},
                )
                manifest = jobs['create-manifests']
                self.assertEqual(
                    {
                        item['image']
                        for item in manifest['strategy']['matrix']['component']
                    },
                    arm64_smoke.IMAGES,
                )
                self.assertEqual(
                    manifest['with']['expected_platforms'],
                    'linux/amd64,linux/arm64',
                )


@unittest.skipUnless(
    shutil.which('kubectl'), 'kubectl is needed to render overlays'
)
class ManifestTests(unittest.TestCase):
    def test_former_consumers_retain_kfp_without_bundled_inverse_proxy(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        stage_manifests(root)
        removed = {
            ('Deployment', 'proxy-agent'),
            ('ConfigMap', 'inverse-proxy-config'),
            ('ServiceAccount', 'proxy-agent-runner'),
            ('Role', 'proxy-agent-runner'),
            ('RoleBinding', 'proxy-agent-runner'),
        }
        for overlay in (
            'manifests/kustomize/env/gcp',
            'manifests/kustomize/env/dev',
            'manifests/kustomize/env/dev/postgresql',
            'manifests/kustomize/sample',
            'manifests/kustomize/env/cert-manager/dev',
            'test/manifests/dev',
        ):
            with self.subTest(overlay=overlay):
                result = subprocess.run(
                    ['kubectl', 'kustomize', str(root / overlay)],
                    env={**os.environ, 'GIT_ALLOW_PROTOCOL': ''},
                    capture_output=True,
                    text=True,
                    timeout=120,
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                resources = list(yaml.safe_load_all(result.stdout))
                identities = {
                    (item['kind'], item['metadata']['name'])
                    for item in resources
                    if item
                }
                self.assertFalse(identities & removed)
                self.assertNotIn('inverse-proxy', result.stdout)
                self.assertIn(('Deployment', 'ml-pipeline'), identities)
                self.assertIn(('Deployment', 'ml-pipeline-ui'), identities)
                if overlay.endswith(('/gcp', '/sample')):
                    self.assertIn(('Deployment', 'cloudsqlproxy'), identities)


if __name__ == '__main__':
    unittest.main()
