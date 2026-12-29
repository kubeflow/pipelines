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
"""Guard the served Metacontroller schema against accidental downgrades."""

import hashlib
import unittest

from manifest_test_utils import render
from manifest_test_utils import REPO_ROOT
from manifest_test_utils import resource

BASE = REPO_ROOT / 'manifests/kustomize/third-party/metacontroller/base'


class MetacontrollerCrdTest(unittest.TestCase):

    def test_crd_source_tracks_controller_image(self) -> None:
        controller = resource(render(BASE), 'StatefulSet', 'metacontroller')
        containers = controller['spec']['template']['spec']['containers']
        image = next(
            c['image'] for c in containers if c['name'] == 'metacontroller')
        tag = image.split('@')[0].rsplit(':', 1)[-1]
        self.assertIn(
            f'https://github.com/metacontroller/metacontroller/blob/{tag}/manifests/production/metacontroller-crds-v1.yaml',
            (BASE / 'kustomization.yaml').read_text(),
            'Refresh crd.yaml and its source URL when updating Metacontroller.')

    def test_controller_fields_and_validation(self):
        objects = render(BASE)

        def spec_fields(plural):
            crd = resource(objects, "CustomResourceDefinition",
                           f"{plural}.metacontroller.k8s.io")
            version = next(v for v in crd["spec"]["versions"]
                           if v["name"] == "v1alpha1" and v["served"])
            schema = version["schema"]["openAPIV3Schema"]
            return schema["properties"]["spec"]["properties"]

        composite = spec_fields("compositecontrollers")
        child = composite["childResources"]["items"]
        decorator = spec_fields("decoratorcontrollers")
        for schema in (
                child,
                composite["parentResource"],
                decorator["resources"]["items"],
                decorator["attachments"]["items"],
        ):
            self.assertEqual(
                schema["properties"]["ignoreStatusChanges"]["type"], "boolean")
        resources = decorator["resources"]["items"]["properties"]
        self.assertEqual(resources["allowDeleteParent"]["type"], "boolean")
        self.assertTrue(
            any("ignoreStatusChanges" in check["rule"]
                for check in child["x-kubernetes-validations"]))

    def test_vendored_crds_match_upstream(self) -> None:
        # SHA-256 of manifests/production/metacontroller-crds-v1.yaml from
        # metacontroller/metacontroller v4.22.10. Verify against the release
        # file, not the local copy, when updating this digest.
        crd = BASE / 'crd.yaml'
        self.assertEqual(
            hashlib.sha256(crd.read_bytes()).hexdigest(),
            '4acc1b4899fcc7321ab7b2deff76a11a8ea6858877fc5e79df344eb57e35da45',
            'Verify crd.yaml against the upstream release, then refresh the '
            'vendored CRDs and their SHA-256 digest together.')


if __name__ == "__main__":
    unittest.main()
