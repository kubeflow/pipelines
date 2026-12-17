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

from pathlib import Path
import unittest

import yaml

WORKFLOWS = Path(__file__).resolve().parents[2] / 'workflows'


def jobs(name: str) -> dict:
    return yaml.safe_load(
        (WORKFLOWS / name).read_text(encoding='utf-8'))['jobs']


class ReleaseImageWorkflowPermissionsTest(unittest.TestCase):

    def test_upgrade_checkouts_disable_persisted_credentials(self):
        for name, job in jobs('upgrade-test.yml').items():
            for step in job.get('steps', []):
                if step.get('uses', '').startswith('actions/checkout@'):
                    with self.subTest(job=name):
                        self.assertIs(
                            step.get('with', {}).get('persist-credentials'),
                            False)

    def test_master_jobs_require_explicit_permissions(self):
        workflow = yaml.safe_load(
            (WORKFLOWS / 'image-builds-master.yml').read_text())
        self.assertEqual(workflow.get('permissions'), {})

    def test_ci_scripts_cover_upgrade_inputs(self):
        workflow = yaml.load(
            (WORKFLOWS / 'ci-scripts-tests.yml').read_text(),
            Loader=yaml.BaseLoader)
        paths = workflow['on']['pull_request']['paths']
        for path in ('.github/workflows/postgresql-image-upgrade.yml',
                     '.github/actions/profile-upgrade/**'):
            with self.subTest(path=path):
                self.assertIn(path, paths)

    def test_ci_scripts_run_when_release_permission_contract_changes(self):
        workflow = yaml.load(
            (WORKFLOWS / 'ci-scripts-tests.yml').read_text(encoding='utf-8'),
            Loader=yaml.BaseLoader)
        paths = workflow['on']['pull_request']['paths']
        for name in ('image-builds-release.yml', 'image-builds-master.yml',
                     'build-and-push.yml', 'create-manifest.yml'):
            with self.subTest(workflow=name):
                self.assertIn(f'.github/workflows/{name}', paths)

    def test_master_callers_match_reusable_job_permissions(self):
        master = jobs('image-builds-master.yml')
        for caller, workflow, job in (
            ('build-images-for-master', 'build-and-push.yml',
             'build-and-push-images'),
            ('create-manifests', 'create-manifest.yml', 'create-manifest'),
        ):
            with self.subTest(caller=caller):
                self.assertNotIn('secrets', master[caller])
                self.assertEqual(master[caller].get('permissions'),
                                 jobs(workflow)[job]['permissions'])

    def test_selected_release_source_cannot_access_repository_caches(self):
        workflow = yaml.safe_load(
            (WORKFLOWS / 'image-builds-release.yml').read_text())
        self.assertEqual(workflow.get('cache-mode'), 'none')
        for name, job in workflow['jobs'].items():
            with self.subTest(job=name):
                self.assertNotIn('cache-mode', job)

    def test_profile_qualification_disables_checkout_and_node_defaults(self):
        job = jobs('image-builds-release.yml')['qualify-profile-upgrade']
        checkout, = (
            step for step in job['steps']
            if step.get('uses', '').startswith('actions/checkout@'))
        action = WORKFLOWS.parent / 'actions/profile-upgrade/action.yml'
        steps = yaml.safe_load(action.read_text())['runs']['steps']
        node, = (
            step for step in steps
            if step.get('uses', '').startswith('actions/setup-node@'))
        with self.subTest('checkout'):
            self.assertIs(checkout['with'].get('persist-credentials'), False)
        with self.subTest('setup-node'):
            self.assertIs(node['with'].get('package-manager-cache'), False)

    def test_reusable_callers_grant_only_required_permissions(self):
        release_jobs = jobs('image-builds-release.yml')
        build = release_jobs['build-images-for-release']
        manifest = release_jobs['create-manifests']

        self.assertEqual(
            build['permissions'], {
                'contents': 'read',
                'packages': 'write',
                'attestations': 'write',
                'id-token': 'write',
            })
        self.assertEqual(
            build['permissions'],
            jobs('build-and-push.yml')['build-and-push-images']['permissions'])
        self.assertEqual(manifest['permissions'], {
            'contents': 'read',
            'packages': 'write',
        })
        self.assertEqual(
            manifest['permissions'],
            jobs('create-manifest.yml')['create-manifest']['permissions'])

        for caller in (build, manifest):
            with self.subTest(caller=caller['uses']):
                self.assertNotIn('secrets', caller)

        self.assertEqual(build['with']['push'], '${{ !inputs.dry_run }}')
        self.assertIn('!inputs.dry_run', manifest['if'])

    def test_profile_qualification_gates_release_tag_publication(self):
        release_jobs = jobs('image-builds-release.yml')
        release_check = release_jobs['qualify-profile-upgrade']
        manifest = release_jobs['create-manifests']
        build = release_jobs['build-images-for-release']
        self.assertIn('qualify-profile-upgrade', manifest['needs'])
        self.assertIn("needs.qualify-profile-upgrade.result == 'success'",
                      manifest['if'])
        self.assertIn("!startsWith(inputs.target_tag, '2.18.')", manifest['if'])
        self.assertEqual(build['with']['src_branch'],
                         '${{ needs.resolve-candidate.outputs.sha }}')
        self.assertEqual(release_check['steps'][0]['with']['ref'],
                         build['with']['src_branch'])
        self.assertEqual(release_check['steps'][1]['with']['pattern'],
                         'digests-*-amd64')
        self.assertEqual(release_check['steps'][2]['uses'],
                         './.github/actions/profile-upgrade')
        self.assertEqual(release_check['steps'][2]['with']['target-tag'],
                         '${{ inputs.target_tag }}')
        self.assertEqual(release_check['steps'][2]['with']['release-digests'],
                         release_check['steps'][1]['with']['path'])

    def test_metadata_isolation_enforcement_is_explicit(self):
        for workflow, job in (('upgrade-test.yml', 'profile-upgrade'),
                              ('image-builds-release.yml',
                               'qualify-profile-upgrade')):
            with self.subTest(workflow=workflow):
                data = yaml.load(
                    (WORKFLOWS / workflow).read_text(), Loader=yaml.BaseLoader)
                inputs = data['on']['workflow_dispatch']['inputs']
                policy = inputs['enforce_profile_isolation']
                self.assertEqual(policy['type'], 'boolean')
                self.assertEqual(policy['default'], 'false')
                action, = (
                    step for step in data['jobs'][job]['steps']
                    if step.get('uses') == './.github/actions/profile-upgrade')
                self.assertEqual(
                    action['with']['metadata-isolation'],
                    "${{ (inputs.enforce_profile_isolation || "
                    "vars.KFP_ENFORCE_PROFILE_ISOLATION == 'true') "
                    "&& 'enforce' || 'report' }}")

    def test_profile_upgrade_sets_up_python_before_source_deploy(self):
        action = WORKFLOWS.parent / 'actions/profile-upgrade/action.yml'
        steps = yaml.safe_load(action.read_text())['runs']['steps']
        before_deploy = []
        for step in steps:
            if 'deploy-profile-upgrade-source.sh' in step.get('run', ''):
                break
            before_deploy.append(step)
        else:
            self.fail('Source deployment step missing')
        self.assertTrue(
            any(
                step.get('uses', '').startswith('actions/setup-python@') and
                step.get('with', {}).get('python-version')
                for step in before_deploy))

    def test_pr_and_release_use_the_same_upgrade_harness(self):
        profile = jobs('upgrade-test.yml')['profile-upgrade']
        self.assertIn('build', profile['needs'])
        checkout = profile['steps'][0]
        self.assertTrue(checkout['uses'].startswith('actions/checkout@'))
        self.assertIs(
            checkout.get('with', {}).get('persist-credentials'), False)
        self.assertEqual(profile['steps'][1]['uses'],
                         './.github/actions/profile-upgrade')
        self.assertNotIn('continue-on-error', profile)


if __name__ == '__main__':
    unittest.main()
