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
"""Exercise image publication boundaries without contacting a registry."""

import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

import yaml
from artifact_workflow_test_support import evaluate, render

ROOT = Path(__file__).resolve().parents[3]
WORKFLOWS = ROOT / '.github/workflows'
DIGEST = 'sha256:' + 'a' * 64


def workflow(name):
    return yaml.safe_load((WORKFLOWS / name).read_text())


class ImagePublicationPermissionsTest(unittest.TestCase):
    def setUp(self) -> None:
        self.jobs = workflow('build-and-push.yml')['jobs']

    def build_job(self, push):
        jobs = [
            job
            for job in self.jobs.values()
            if evaluate(job['if'], {'inputs': {'push': push}})
        ]
        self.assertEqual(len(jobs), 1)
        return jobs[0]

    def test_dry_run_cannot_write_packages_attestations_or_request_oidc(
        self,
    ) -> None:
        job = self.build_job(False)
        self.assertEqual(
            job['permissions'],
            {
                'contents': 'read',
                'packages': 'read',
            },
        )
        context = {
            'inputs': {'push': False},
            'steps': {'check_tag': {'outcome': 'success'}},
        }
        for step in job['steps']:
            if (
                step.get('uses', '').startswith(
                    (
                        'actions/upload-artifact@',
                        'actions/attest-build-provenance@',
                    )
                )
                or step['name'] == 'Export digest'
            ):
                with self.subTest(step=step['name']):
                    if step['name'] == 'Retain binary provenance':
                        continue
                    self.assertFalse(evaluate(step['if'], context))

    def test_publication_retains_digest_record_and_provenance(self) -> None:
        job = self.build_job(True)
        self.assertEqual(
            job['permissions'],
            {
                'contents': 'read',
                'packages': 'write',
                'attestations': 'write',
                'id-token': 'write',
            },
        )
        steps = {step['name']: step for step in job['steps']}
        context = {
            'inputs': {'push': True},
            'steps': {'check_tag': {'outcome': 'success'}},
        }
        for name in (
            'Export digest',
            'Upload digest',
            'Generate artifact attestation',
        ):
            self.assertTrue(evaluate(steps[name]['if'], context))
        exported = steps['Export digest']['env']
        self.assertEqual(exported['DIGEST'], '${{ steps.push.outputs.digest }}')
        self.assertEqual(
            exported['SOURCE_SHA'], '${{ steps.get_commit.outputs.sha }}'
        )
        self.assertEqual(exported['PLATFORM'], '${{ inputs.platforms }}')
        self.assertEqual(
            steps['Generate artifact attestation']['with']['subject-digest'],
            exported['DIGEST'],
        )
        self.assertEqual(
            steps['Upload digest']['with']['name'],
            'digests-${{ inputs.app_to_build }}-${{ inputs.arch_tag }}-${{ github.run_attempt }}',
        )

    def test_reusable_callers_explicitly_allow_only_the_callee_contract(
        self,
    ) -> None:
        for name in ('image-builds-master.yml', 'image-builds-release.yml'):
            for job in workflow(name)['jobs'].values():
                if 'uses' not in job:
                    continue
                with self.subTest(workflow=name, callee=job['uses']):
                    self.assertNotIn('secrets', job)
                    callee = workflow(Path(job['uses']).name)
                    required = {}
                    rank = {'read': 1, 'write': 2}
                    for called_job in callee['jobs'].values():
                        for permission, level in called_job[
                            'permissions'
                        ].items():
                            if rank[level] > rank.get(
                                required.get(permission), 0
                            ):
                                required[permission] = level
                    self.assertEqual(job['permissions'], required)

    def test_manifest_publication_has_no_oidc_or_attestation_grant(
        self,
    ) -> None:
        job = workflow('create-manifest.yml')['jobs']['create-manifest']
        self.assertEqual(
            job['permissions'],
            {
                'contents': 'read',
                'packages': 'write',
            },
        )

    def test_local_action_remains_available_for_post_job_cleanup(self):
        steps = self.build_job(True)['steps']
        setup = next(
            i
            for i, step in enumerate(steps)
            if step['name'] == 'Set up provenance reader'
        )
        prepare = next(
            i
            for i, step in enumerate(steps)
            if step['name'] == 'Prepare image source context'
        )
        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory) / 'workspace'
            temporary = Path(directory) / 'runner-temp'
            temporary.mkdir()
            action = workspace / steps[setup]['uses'] / 'action.yml'
            action.parent.mkdir(parents=True)
            action.write_text('runs: {using: composite, steps: []}\n')
            for step in steps[setup + 1 : prepare]:
                if 'run' in step:
                    subprocess.run(
                        ['bash', '-e', '-c', step['run']],
                        cwd=workspace,
                        env=dict(os.environ, RUNNER_TEMP=str(temporary)),
                        check=True,
                    )
            self.assertTrue(
                action.is_file(),
                'Post-job cleanup cannot resolve the local action definition',
            )

    def test_verified_archive_precedes_digest_handoff(self) -> None:
        steps = self.build_job(True)['steps']
        names = [step['name'] for step in steps]
        self.assertLess(
            names.index('Prepare image source context'),
            names.index('Build and push Image'),
        )
        self.assertLess(
            names.index('Verify built binary provenance'),
            names.index('Export digest'),
        )
        verify = steps[names.index('Verify built binary provenance')]
        self.assertNotIn('continue-on-error', verify)
        self.assertIn('image-build-provenance.py" verify', verify['run'])
        self.assertIn('image="$IMAGE_NAME@$DIGEST"', verify['run'])
        self.assertIn('--platform "$PLATFORM"', verify['run'])
        self.assertIn('--sha "$SOURCE_SHA"', verify['run'])

    def test_provenance_requires_pull_of_exact_platform_and_digest(
        self,
    ) -> None:
        verify = next(
            step
            for step in self.build_job(True)['steps']
            if step['name'] == 'Verify built binary provenance'
        )
        image = 'ghcr.io/kubeflow/kfp-profile-controller'
        reference = f'{image}@{DIGEST}'
        unknown = 'Error response from daemon: manifest unknown'
        not_found = (
            f'Error response from daemon: failed to resolve reference '
            f'"{reference}": {reference}: not found'
        )
        for error, failures, attempts, succeeds in (
            (unknown, 0, 1, True),
            (unknown, 1, 2, True),
            (not_found, 1, 2, True),
            (unknown, 10, 4, False),
            ('Error response from daemon: unauthorized', 1, 1, False),
            ('no matching manifest for linux/amd64', 1, 1, False),
            (not_found.replace(DIGEST, 'sha256:' + 'b' * 64), 1, 1, False),
        ):
            with self.subTest(error=error, failures=failures):
                with tempfile.TemporaryDirectory() as directory:
                    workspace = Path(directory)
                    (workspace / '.publication-tooling').symlink_to(ROOT)
                    docker = workspace / 'docker'
                    docker.write_text("""#!/bin/bash
printf '%s\\n' "$*" >> "$PULL_LOG"
if [ "$(wc -l < "$PULL_LOG")" -le "$FAILURES" ]; then
    printf '%s\\n' "$PULL_ERROR" >&2
    exit 1
fi
""")
                    docker.chmod(0o755)
                    pull_log = workspace / 'pull.log'
                    result = subprocess.run(
                        ['bash', '-e', '-c', verify['run']],
                        cwd=workspace,
                        env=dict(
                            os.environ,
                            PATH=f'{workspace}{os.pathsep}{os.environ["PATH"]}',
                            GITHUB_WORKSPACE=directory,
                            RUNNER_TEMP=directory,
                            INPUT_PUSH='true',
                            IMAGE_NAME=image,
                            DIGEST=DIGEST,
                            SOURCE_SHA='b' * 40,
                            DOCKERFILE='non-go/Dockerfile',
                            PLATFORM='linux/amd64',
                            FAILURES=str(failures),
                            PULL_ERROR=error,
                            PULL_LOG=str(pull_log),
                        ),
                        capture_output=True,
                        text=True,
                        timeout=15,
                    )
                    self.assertEqual(
                        result.returncode, int(not succeeds), result.stderr
                    )
                    self.assertEqual(
                        pull_log.read_text().splitlines(),
                        [f'pull --platform linux/amd64 {reference}'] * attempts,
                    )
                    evidence = (
                        workspace / 'publication-provenance/go-provenance.json'
                    )
                    if succeeds:
                        self.assertEqual(
                            json.loads(evidence.read_text())['status'],
                            'not-a-kfp-go-image',
                        )
                    else:
                        self.assertFalse(evidence.exists())
                    if failures:
                        self.assertIn(error, result.stderr)

    def run_build(self, push, digest):
        job = self.build_job(push)
        build = next(step for step in job['steps'] if step.get('id') == 'push')
        context = {
            'inputs': {
                'docker_file': 'docker files/Dockerfile',
                'image_context': 'build context',
                'platforms': 'linux/arm64',
                'push': push,
                'target_tag': '3.0.0-rc.1',
                'app_to_build': 'kfp-api-server',
            },
            'env': {'IMAGE_REGISTRY': 'ghcr.io', 'IMAGE_ORG': 'kubeflow'},
            'steps': {
                'source_context': {
                    'outputs': {
                        'dockerfile': 'docker files/Dockerfile',
                        'context': 'build context',
                    }
                },
                'meta': {'outputs': {'labels': 'example.name=literal value'}},
                'frontend_node': {'outputs': {'version': '24.4.0'}},
                'get_commit': {'outputs': {'sha': 'b' * 40}},
            },
        }
        with tempfile.TemporaryDirectory() as directory:
            temporary = Path(directory)
            wrapper = (
                temporary
                / '.github/resources/scripts/docker-buildx-build-with-retry.sh'
            )
            wrapper.parent.mkdir(parents=True)
            wrapper.write_text("""#!/usr/bin/env bash
set -euo pipefail
printf '%s\\0' "$@" > "$BUILD_ARGUMENTS"
while [ "$#" -gt 0 ]; do
  if [ "$1" = --metadata-file ]; then
    printf '{"containerimage.digest":"%s"}' "$BUILD_DIGEST" > "$2"
    break
  fi
  shift
done
""")
            arguments = temporary / 'arguments'
            output = temporary / 'output'
            environment = os.environ.copy()
            environment.update(
                {
                    key: render(value, context)
                    for key, value in build['env'].items()
                }
            )
            environment.update(
                {
                    'BUILD_ARGUMENTS': str(arguments),
                    'BUILD_DIGEST': digest,
                    'GITHUB_OUTPUT': str(output),
                    'RUNNER_TEMP': str(temporary),
                }
            )
            result = subprocess.run(
                ['bash', '-e', '-o', 'pipefail', '-c', build['run']],
                cwd=temporary,
                env=environment,
                capture_output=True,
                text=True,
            )
            return (
                result,
                arguments.read_bytes().decode().split('\0')[:-1],
                output.read_text() if output.exists() else '',
            )

    def test_actual_build_command_preserves_dry_run_and_publication_outputs(
        self,
    ) -> None:
        for push in (False, True):
            with self.subTest(push=push):
                result, arguments, output = self.run_build(push, DIGEST)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn(
                    '--provenance=mode=min' if push else '--provenance=false',
                    arguments,
                )
                if push:
                    self.assertIn(
                        'type=image,name=ghcr.io/kubeflow/kfp-api-server,'
                        'push-by-digest=true,name-canonical=true,push=true',
                        arguments,
                    )
                else:
                    self.assertTrue(
                        any(
                            a.startswith('type=docker,dest=') for a in arguments
                        )
                    )
                self.assertEqual(arguments.count('--output'), 1)
                self.assertEqual(
                    arguments[arguments.index('--platform') + 1], 'linux/arm64'
                )
                self.assertEqual(
                    arguments[arguments.index('--file') + 1],
                    'docker files/Dockerfile',
                )
                self.assertEqual(arguments[-1], 'build context')
                self.assertIn('COMMIT_SHA=' + 'b' * 40, arguments)
                self.assertIn('NODE_VERSION=24.4.0', arguments)
                self.assertEqual(output, f'digest={DIGEST}\n')

    def test_only_publication_requires_a_registry_digest(self) -> None:
        for push in (False, True):
            with self.subTest(push=push):
                result, _, output = self.run_build(push, '')
                self.assertEqual(result.returncode, 1 if push else 0)
                self.assertEqual(output, '')
                if push:
                    self.assertIn('without a container digest', result.stdout)


if __name__ == '__main__':
    unittest.main()
