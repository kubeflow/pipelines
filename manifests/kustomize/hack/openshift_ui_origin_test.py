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
"""Check that the OpenShift UI can verify browser origins behind edge TLS."""

import unittest

from manifest_test_utils import render
from manifest_test_utils import REPO_ROOT
from manifest_test_utils import resource


class OpenShiftUIOriginTest(unittest.TestCase):

    def test_ui_trusts_only_the_protocol_set_by_the_route(self) -> None:
        resources = render(REPO_ROOT / 'manifests/kustomize/env/openshift/base')
        route = resource(resources, 'Route', 'ml-pipeline-ui')
        self.assertEqual(route['spec']['tls']['termination'], 'edge')
        # The router appends to client-supplied headers unless told to replace.
        self.assertEqual(
            route['metadata']['annotations']
            ['haproxy.router.openshift.io/set-forwarded-headers'],
            'replace',
        )
        deployment = resource(resources, 'Deployment', 'ml-pipeline-ui')
        container = deployment['spec']['template']['spec']['containers'][0]
        env = {item['name']: item.get('value') for item in container['env']}
        self.assertEqual(env['UI_TRUST_PROXY_PROTO'], 'true')


if __name__ == '__main__':
    unittest.main()
