"""Contracts for one image producer and overlapping shared-image consumers."""

import json
import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[3]
WORKFLOWS = ROOT / '.github/workflows'
CONSUMERS = (
    'api-server-tests.yml',
    'e2e-test-frontend.yml',
    'e2e-test.yml',
    'kfp-kubernetes-native-migration-tests.yaml',
    'kfp-sdk-client-tests.yml',
    'kfp-webhooks.yml',
    'third-party-image-upgrades.yml',
    'arm64-presubmit.yml',
    'upgrade-test.yml',
    'tensorboard-acceptance.yml',
)
IMAGES = {
    'apiserver',
    'persistenceagent',
    'scheduledworkflow',
    'launcher',
    'driver',
    'frontend',
    'viewer-crd-controller',
    'profile-controller',
    'tensorboard',
}


def workflow(name):
    result = yaml.safe_load((WORKFLOWS / name).read_text())
    if 'on' in result:
        result[True] = result['on']
    return result


class SharedImageProducerTest(unittest.TestCase):
    def test_pr_planner_installs_workflow_parser(self) -> None:
        steps = workflow('ci-images.yml')['jobs']['source']['steps']
        plan = next(
            i for i, step in enumerate(steps) if step.get('id') == 'plan'
        )
        prepare = steps[:plan]
        setup = next(
            i
            for i, step in enumerate(prepare)
            if step.get('uses', '').startswith('actions/setup-python@')
        )
        install = next(
            i
            for i, step in enumerate(prepare)
            if step.get('run')
            == 'python3 -m pip install -r .github/scripts/requirements.txt'
        )
        self.assertLess(setup, install)
        for step in (prepare[setup], prepare[install]):
            self.assertEqual(step['if'], "github.event_name == 'pull_request'")

    def test_queue_planner_needs_no_workflow_parser(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            event = Path(directory) / 'event.json'
            output = Path(directory) / 'output'
            event.write_text('{"merge_group":{"base_ref":"refs/heads/main"}}')
            subprocess.run(
                [
                    shutil.which('node'),
                    '.github/resources/scripts/shared_ci_image_plan.js',
                ],
                env=dict(
                    os.environ,
                    PATH=directory,
                    GITHUB_EVENT_NAME='merge_group',
                    GITHUB_EVENT_PATH=str(event),
                    GITHUB_OUTPUT=str(output),
                ),
                cwd=ROOT,
                check=True,
            )
            self.assertCountEqual(
                output.read_text().splitlines(), ['amd64=true', 'arm64=true']
            )

    def test_local_inventory_selects_arm64_for_presubmit(self) -> None:
        script = """
const assert = require('node:assert/strict');
const {loadLocalInventory} = require('./.github/resources/scripts/ci_expected_workflows');
const {architectures} = require('./.github/resources/scripts/shared_ci_image_plan');
const {inventory} = loadLocalInventory(process.cwd());
const event = {pull_request: {base: {ref: 'master'}}};
assert.deepEqual(architectures(inventory, 'pull_request', event,
  ['.github/workflows/arm64-presubmit.yml']), {amd64: false, arm64: true});
"""
        subprocess.run(['node', '-e', script], cwd=ROOT, check=True)

    def test_queue_architectures_accept_only_supported_base_branches(
        self,
    ) -> None:
        script = """
const {architectures} = require('./.github/resources/scripts/shared_ci_image_plan');
const assert = require('node:assert/strict');
for (const branch of ['master', 'main', 'release-2.18']) {
  assert.deepEqual(architectures({}, 'merge_group',
    {merge_group: {base_ref: `refs/heads/${branch}`}}, []),
    {amd64: true, arm64: true});
}
assert.throws(() => architectures({}, 'merge_group',
  {merge_group: {base_ref: 'refs/heads/release-2.19'}}, []));
"""
        subprocess.run(['node', '-e', script], cwd=ROOT, check=True)

    def test_profile_runtime_is_built_and_published_on_both_architectures(
        self,
    ) -> None:
        from arm64_smoke import CI_IMAGES, CONTROL_IMAGES
        from osv_manifest_images import is_first_party
        from shared_ci_images import IMAGES as shared_images

        context = 'manifests/kustomize/base/installs/multi-user/pipelines-profile-controller'
        for line in ('master', 'release'):
            jobs = workflow(f'image-builds-{line}.yml')['jobs']
            matrix = jobs[f'build-images-for-{line}']['strategy']['matrix']
            profile = [
                item
                for item in matrix['image']
                if item['name'] == 'kfp-profile-controller'
            ]
            self.assertEqual(
                profile,
                [
                    {
                        'name': 'kfp-profile-controller',
                        'dockerfile': context + '/Dockerfile',
                        'context': context,
                    }
                ],
            )
            self.assertEqual(
                {item['platform'] for item in matrix['arch']},
                {'linux/amd64', 'linux/arm64'},
            )
            self.assertIn(
                {'image': 'kfp-profile-controller'},
                jobs['create-manifests']['strategy']['matrix']['component'],
            )
        self.assertIn('profile-controller', shared_images)
        self.assertEqual(
            CI_IMAGES['kfp-profile-controller'], 'profile-controller'
        )
        self.assertNotIn('kfp-profile-controller', CONTROL_IMAGES)
        self.assertTrue(
            is_first_party('ghcr.io/kubeflow/kfp-profile-controller:2.18.1')
        )

    def test_tensorboard_filters_match_producer_for_docs_and_runtime(
        self,
    ) -> None:
        triggers = {
            name: workflow(name)[True]['pull_request']
            for name in ('ci-images.yml', 'tensorboard-acceptance.yml')
        }
        script = """
const {applicable} = require('./.github/resources/scripts/ci_expected_workflows');
const assert = require('node:assert/strict');
const triggers = JSON.parse(process.argv[1]);
for (const file of ['backend/src/tensorboard/README.md',
                    'backend/src/tensorboard/OWNERS', 'test/tensorboard/README.md']) {
  for (const [name, trigger] of Object.entries(triggers)) {
    assert.equal(applicable(trigger, 'main', [file]), false, name + ':' + file);
  }
}
for (const files of [['backend/src/tensorboard/tensorboard.sh'],
                     ['test/tensorboard/deployed.py'],
                     ['backend/src/tensorboard/README.md', 'test/tensorboard/deployed.py']]) {
  for (const [name, trigger] of Object.entries(triggers)) {
    assert.equal(applicable(trigger, 'main', files), true, name + ':' + files);
  }
}
"""
        subprocess.run(
            ['node', '-e', script, json.dumps(triggers)], cwd=ROOT, check=True
        )

    def test_only_shared_producer_calls_image_builder(self) -> None:
        callers = []
        for path in WORKFLOWS.glob('*.y*ml'):
            for name, job in yaml.safe_load(path.read_text())['jobs'].items():
                if job.get('uses') == './.github/workflows/image-builds.yml':
                    callers.append((path.name, name, job.get('with', {})))
        self.assertCountEqual(
            callers,
            [
                (
                    'ci-images.yml',
                    'amd64',
                    {
                        'architecture': 'amd64',
                        'shared': True,
                        'cache-write': "${{ github.event_name == 'push' && github.ref == "
                        "format('refs/heads/{0}', github.event.repository.default_branch) }}",
                    },
                ),
                (
                    'ci-images.yml',
                    'arm64',
                    {'architecture': 'arm64', 'shared': True},
                ),
            ],
        )
        for name in CONSUMERS:
            self.assertNotIn('build', workflow(name)['jobs'])

    def test_source_identity_precedes_plan_and_revision_cancellation_is_disabled(
        self,
    ) -> None:
        definition = workflow('ci-images.yml')
        concurrency = definition['concurrency']
        self.assertIn('github.sha', concurrency['group'])
        self.assertFalse(concurrency['cancel-in-progress'])
        steps = definition['jobs']['source']['steps']
        source = next(
            i
            for i, step in enumerate(steps)
            if step.get('name') == 'Publish source identity before image builds'
        )
        plan = next(
            i for i, step in enumerate(steps) if step.get('id') == 'plan'
        )
        self.assertLess(source, plan)
        self.assertEqual(
            steps[source]['with']['name'],
            'ci-image-source-attempt-${{ github.run_attempt }}',
        )

    def test_producer_filters_cover_every_active_consumer(self) -> None:
        producer = workflow('ci-images.yml')[True]['pull_request']['paths']
        for name in CONSUMERS:
            paths = workflow(name)[True]['pull_request']['paths']
            for pattern in paths:
                self.assertIn(pattern, producer, (name, pattern))
        self.assertIn('!**/*.md', producer)
        self.assertIn('!**/OWNERS', producer)

    def test_bundled_provenance_precedes_upload_and_bundle(self) -> None:
        definition = workflow('image-builds.yml')
        self.assertFalse(
            definition[True]['workflow_call']['inputs']['shared']['default']
        )
        self.assertEqual(
            set(definition['jobs']),
            {'image-build', 'runtime-base-images', 'image-bundle'},
        )
        bundle = definition['jobs']['image-bundle']
        self.assertEqual(bundle['needs'], 'image-build')
        self.assertEqual(bundle['if'], 'inputs.shared')
        download = next(
            step
            for step in bundle['steps']
            if step.get('uses')
            == './.github/actions/download-artifact-with-retry'
        )
        self.assertNotIn('github-token', download['with'])
        from shared_ci_images import IMAGES as required_images

        names = download['with']['pattern'].split('}', 1)[0].removeprefix('{')
        self.assertEqual(set(names.split(',')), set(required_images))
        self.assertIn('github.run_attempt', download['with']['pattern'])
        self.assertIn('inputs.architecture', download['with']['pattern'])
        verify = next(
            step
            for step in bundle['steps']
            if 'shared_ci_images.py bundle' in step.get('run', '')
        )
        upload = next(
            step
            for step in bundle['steps']
            if step.get('uses', '').startswith('actions/upload-artifact@')
        )
        self.assertLess(
            bundle['steps'].index(verify), bundle['steps'].index(upload)
        )
        self.assertNotIn('continue-on-error', verify)
        for name in ('image-build', 'runtime-base-images'):
            steps = definition['jobs'][name]['steps']
            uploads = [
                step
                for step in steps
                if step.get('uses', '').startswith('actions/upload-artifact@')
                and step.get('id') != 'upload-go-provenance'
            ]
            self.assertEqual(len(uploads), 1)
            upload = uploads[0]
            self.assertIn('inputs.shared', upload['with']['name'])
            self.assertIn('github.run_attempt', upload['with']['name'])
            record = next(
                step
                for step in steps
                if 'shared_ci_images.py record' in step.get('run', '')
            )
            self.assertLess(steps.index(record), steps.index(upload))
            self.assertIn('inputs.shared', record['if'])
            self.assertIn('.provenance.json', record['run'])
            self.assertNotIn('--artifact-id', record['run'])
            self.assertNotIn('GH_TOKEN', record.get('env', {}))
            self.assertNotIn('continue-on-error', record)
            if name == 'runtime-base-images':
                self.assertEqual(
                    record['env']['ARCHIVE_DIRECTORY'], upload['with']['path']
                )
                self.assertIn('--directory "$ARCHIVE_DIRECTORY"', record['run'])
                self.assertIn(
                    '--output "$ARCHIVE_DIRECTORY/runtime-base-images.provenance.json"',
                    record['run'],
                )
            else:
                self.assertIn(
                    '--output "$ARTIFACTS_PATH/$ARTIFACT_NAME.provenance.json"',
                    record['run'],
                )
                self.assertIn(
                    '${{ env.ARTIFACTS_PATH }}/${{ env.ARTIFACT_NAME }}.provenance.json',
                    upload['with']['path'],
                )
        image_steps = definition['jobs']['image-build']['steps']
        record = next(
            step
            for step in image_steps
            if step.get('name') == 'Record shared image identity'
        )
        arm_record = next(
            step
            for step in image_steps
            if step.get('name') == 'Record ARM image identity'
        )
        self.assertLess(
            image_steps.index(arm_record), image_steps.index(record)
        )

    def test_native_builds_and_retry_use_verified_git_context(self) -> None:
        steps = workflow('image-builds.yml')['jobs']['image-build']['steps']
        prepare = next(s for s in steps if s.get('id') == 'go-context')
        self.assertIn('image-build-provenance.py prepare', prepare['run'])
        self.assertIn('--sha "$GITHUB_SHA"', prepare['run'])
        self.assertEqual(
            prepare['env']['IMAGE_CONTEXT'], '${{ matrix.context }}'
        )
        self.assertIn('--context "$IMAGE_CONTEXT"', prepare['run'])
        for name in ('save-image', 'rebuild'):
            build = next(s for s in steps if s.get('id') == name)
            self.assertEqual(
                build['with']['context'],
                '${{ steps.go-context.outputs.context }}',
            )
            self.assertEqual(
                build['with']['file'],
                '${{ steps.go-context.outputs.dockerfile }}',
            )
            self.assertLess(steps.index(prepare), steps.index(build))
        verify = next(
            s
            for s in steps
            if s.get('name') == 'Verify native Go image provenance'
        )
        self.assertIn('docker load --input', verify['run'])
        self.assertIn('image-build-provenance.py verify', verify['run'])
        self.assertIn('--platform "linux/$TARGET_ARCH"', verify['run'])
        self.assertNotIn('continue-on-error', verify)
        for name in (
            'Record ARM image identity',
            'Record shared image identity',
            'Upload artifact',
        ):
            record = next(s for s in steps if s.get('name') == name)
            self.assertLess(steps.index(verify), steps.index(record))
            self.assertNotIn('always()', record['if'])
        upload = next(s for s in steps if s.get('id') == 'upload-image')
        self.assertNotIn('.go-provenance/', upload['with']['path'])
        evidence = next(
            s for s in steps if s.get('id') == 'upload-go-provenance'
        )
        self.assertIn('.go-provenance/', evidence['with']['path'])
        self.assertIn('github.run_attempt', evidence['with']['name'])
        self.assertIn('env.ARTIFACT_NAME', evidence['with']['name'])
        self.assertEqual(
            evidence['if'], "${{ steps.verify-go.outcome == 'success' }}"
        )
        self.assertEqual(evidence['with']['if-no-files-found'], 'error')
        self.assertLess(steps.index(verify), steps.index(evidence))

    def test_live_pr_revision_changes_cannot_skip_an_architecture(self) -> None:
        script = """
const assert = require('node:assert/strict');
const {pullRequestArchitectures} = require('./.github/resources/scripts/shared_ci_image_plan');
const pr = {number: 23, changed_files: 1,
  head: {sha: 'a'.repeat(40), ref: 'feature', repo: {id: 2, full_name: 'fork/repo'}},
  base: {sha: 'b'.repeat(40), ref: 'master', repo: {id: 1, full_name: 'upstream/repo'}}};
const inventory = {workflows: [
  {path: '.github/workflows/e2e-test.yml', pull_request: {paths: ['test/**']}},
  {path: '.github/workflows/arm64-presubmit.yml', pull_request: {paths: ['frontend/**']}}
]};
for (const phase of ['before', 'after']) {
  for (const side of ['head', 'base']) {
    for (const field of ['sha', 'ref', 'repo.id', 'repo.full_name']) {
      const changed = structuredClone(pr);
      const [key, child] = field.split('.');
      if (child) changed[side][key][child] = child === 'id' ? 3 : 'other/repo';
      else changed[side][key] = field === 'sha' ? 'c'.repeat(40) : 'other';
      let snapshots = 0;
      const request = (endpoint) => endpoint.includes('/files')
        ? [[{filename: 'test/new-revision-only.txt'}]]
        : (++snapshots === (phase === 'before' ? 1 : 2) ? changed : pr);
      const warnings = [];
      assert.deepEqual(pullRequestArchitectures(inventory, {pull_request: pr}, request,
        message => warnings.push(message)), {amd64: true, arm64: true}, `${phase}:${side}:${field}`);
      assert.equal(warnings.length, 1);
    }
  }
}
const calls = [];
assert.deepEqual(pullRequestArchitectures(inventory, {pull_request: pr}, endpoint => {
  calls.push(endpoint);
  return endpoint.includes('/files') ? [[{filename: 'test/stable.txt'}]] : pr;
}), {amd64: true, arm64: false});
assert.deepEqual(calls, ['pulls/23', 'pulls/23/files?per_page=100', 'pulls/23']);
"""
        subprocess.run(['node', '-e', script], cwd=ROOT, check=True)

    def test_architecture_plan_reuses_consumer_filters_and_preserves_pause(
        self,
    ) -> None:
        definitions = []
        for name in CONSUMERS:
            definitions.append(
                {
                    'path': f'.github/workflows/{name}',
                    'pull_request': workflow(name)[True]['pull_request'],
                }
            )
        fixtures = [
            (
                'pull_request',
                'frontend/src/example.tsx',
                {'amd64': True, 'arm64': True},
            ),
            (
                'pull_request',
                'test/frontend-integration-test/example.ts',
                {'amd64': True, 'arm64': False},
            ),
            (
                'pull_request',
                '.github/workflows/arm64-presubmit.yml',
                {'amd64': False, 'arm64': True},
            ),
            (
                'pull_request',
                '.github/workflows/third-party-image-upgrades.yml',
                {'amd64': True, 'arm64': False},
            ),
            (
                'pull_request',
                'docs/example.md',
                {'amd64': False, 'arm64': False},
            ),
            (
                'pull_request',
                'manifests/kustomize/third-party/seaweedfs/UPGRADE.md',
                {'amd64': False, 'arm64': False},
            ),
            (
                'pull_request',
                '.github/workflows/upgrade-test.yml',
                {'amd64': True, 'arm64': False},
            ),
            ('push', 'docs/example.md', {'amd64': True, 'arm64': False}),
            ('workflow_dispatch', '', {'amd64': True, 'arm64': True}),
        ]
        fixtures.extend(
            ('pull_request', path, {'amd64': True, 'arm64': True})
            for path in (
                'release/kfpr/go_build_provenance.py',
                'release/kfpr/read_go_buildinfo.go',
                '.github/resources/scripts/image-build-provenance.py',
            )
        )
        script = """
const {architectures} = require('./.github/resources/scripts/shared_ci_image_plan');
const data = JSON.parse(process.argv[1]);
for (const [event, file, expected] of data.fixtures) {
  const actual = architectures({workflows: data.definitions}, event,
    {pull_request: {base: {ref: 'master'}}}, [file]);
  require('node:assert/strict').deepEqual(actual, expected, event + ':' + file);
}
"""
        subprocess.run(
            [
                'node',
                '-e',
                script,
                json.dumps({'definitions': definitions, 'fixtures': fixtures}),
            ],
            cwd=ROOT,
            check=True,
        )


if __name__ == '__main__':
    unittest.main()
