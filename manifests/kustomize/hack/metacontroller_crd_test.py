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

import unittest

from tensorboard_signing_key_test import REPO_ROOT, render, resource


class MetacontrollerCrdTest(unittest.TestCase):
    def test_controller_fields_and_validation(self) -> None:
        objects = render(
            REPO_ROOT / 'manifests/kustomize/third-party/metacontroller/base'
        )

        def spec_fields(plural: str) -> dict[str, dict]:
            crd = resource(
                objects,
                'CustomResourceDefinition',
                f'{plural}.metacontroller.k8s.io',
            )
            version = next(
                v
                for v in crd['spec']['versions']
                if v['name'] == 'v1alpha1' and v['served']
            )
            schema = version['schema']['openAPIV3Schema']
            return schema['properties']['spec']['properties']

        composite = spec_fields('compositecontrollers')
        child = composite['childResources']['items']
        decorator = spec_fields('decoratorcontrollers')
        for schema in (
            child,
            composite['parentResource'],
            decorator['resources']['items'],
            decorator['attachments']['items'],
        ):
            self.assertEqual(
                schema['properties']['ignoreStatusChanges']['type'], 'boolean'
            )
        resources = decorator['resources']['items']['properties']
        self.assertEqual(resources['allowDeleteParent']['type'], 'boolean')
        self.assertTrue(
            any(
                'ignoreStatusChanges' in check['rule']
                for check in child['x-kubernetes-validations']
            )
        )


if __name__ == '__main__':
    unittest.main()
