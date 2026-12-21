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

import contextlib
import copy
import importlib.util
import io
import json
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import third_party_upgrade_scan as scan
import yaml


def report(ids):
    return {
        'results': [
            {
                'source': {'path': '/packages', 'type': 'os'},
                'packages': [
                    {
                        'package': {
                            'name': 'test',
                            'version': '1',
                            'ecosystem': 'Go',
                        },
                        'vulnerabilities': [
                            {
                                'id': identifier,
                                'aliases': aliases,
                                'affected': [
                                    {
                                        'package': {
                                            'name': 'test',
                                            'ecosystem': 'Go',
                                        },
                                        'versions': ['1'],
                                    }
                                ],
                            }
                            for identifier, aliases in ids
                        ],
                    }
                ],
            }
        ]
    }


class ImageUpgradeScanTest(unittest.TestCase):
    def test_manifest_selects_named_container_and_executor(self):
        with tempfile.TemporaryDirectory() as temporary:
            checkout = Path(temporary)
            for target, (relative, name) in scan.TARGETS.items():
                path = checkout / relative
                path.parent.mkdir(parents=True, exist_ok=True)
                manifest = {
                    'spec': {
                        'template': {
                            'spec': {
                                'containers': [
                                    {'name': 'unrelated', 'image': 'wrong:1'},
                                    {
                                        'name': name,
                                        'image': 'right:2',
                                        'args': [
                                            '--executor-image',
                                            'executor:2',
                                        ],
                                    },
                                ]
                            }
                        }
                    }
                }
                path.write_text(yaml.safe_dump(manifest))
                self.assertEqual(
                    scan.image_reference(checkout, target),
                    'executor:2' if target == 'argo-executor' else 'right:2',
                )
                container = manifest['spec']['template']['spec']['containers'][
                    1
                ]
                if target == 'argo-executor':
                    container['env'] = [
                        {
                            'name': 'ARGO_EXECUTOR_IMAGE',
                            'value': 'conflicting:3',
                        }
                    ]
                else:
                    manifest['spec']['template']['spec']['containers'].append(
                        container
                    )
                path.write_text(yaml.safe_dump(manifest))
                with self.assertRaises(ValueError):
                    scan.image_reference(checkout, target)

    def test_profile_runtime_is_built_from_checkout_not_pulled(self):
        with tempfile.TemporaryDirectory() as temporary:
            checkout = Path(temporary)
            context = (
                checkout / Path(scan.TARGETS['profile-controller'][0]).parent
            )
            context.mkdir(parents=True)
            (context / 'Dockerfile').write_text('FROM python:3.13-slim\n')
            (context / 'requirements.txt').write_text('botocore==1.43.29\n')
            sha = 'c' * 40
            with (
                mock.patch.object(scan.subprocess, 'run') as build,
                mock.patch.object(
                    scan.subprocess,
                    'check_output',
                    side_effect=[
                        (context / 'Dockerfile').read_bytes(),
                        (context / 'requirements.txt').read_bytes(),
                    ],
                ),
            ):
                receipt = scan.build_profile_image(
                    checkout,
                    'ghcr.io/kubeflow/kfp-profile-controller:master',
                    sha,
                )
            command = build.call_args.args[0]
            self.assertEqual(command[-1], str(context))
            self.assertIn('--load', command)
            self.assertIn('linux/amd64', command)
            self.assertIn(f'org.opencontainers.image.revision={sha}', command)
            self.assertEqual(
                receipt['image'], f'kfp-profile-controller:compat-{sha}'
            )
            self.assertEqual(
                set(receipt['recipe_sha256']),
                {'Dockerfile', 'requirements.txt'},
            )
            self.assertTrue(
                all(
                    len(value) == 64
                    for value in receipt['recipe_sha256'].values()
                )
            )

    def test_dirty_profile_recipe_cannot_claim_committed_source(self):
        with tempfile.TemporaryDirectory() as temporary:
            checkout = Path(temporary)
            context = (
                checkout / Path(scan.TARGETS['profile-controller'][0]).parent
            )
            context.mkdir(parents=True)
            (context / 'Dockerfile').write_text('FROM changed\n')
            with (
                mock.patch.object(
                    scan.subprocess,
                    'check_output',
                    return_value=b'FROM original\n',
                ),
                mock.patch.object(scan.subprocess, 'run') as build,
            ):
                with self.assertRaisesRegex(
                    ValueError, 'differs from source SHA'
                ):
                    scan.build_profile_image(
                        checkout,
                        'ghcr.io/kubeflow/kfp-profile-controller:master',
                        'c' * 40,
                    )
                build.assert_not_called()

    def test_profile_runtime_missing_recipe_does_not_fall_back_to_registry(
        self,
    ):
        with (
            tempfile.TemporaryDirectory() as temporary,
            mock.patch.object(scan.subprocess, 'run') as build,
        ):
            with self.assertRaises(FileNotFoundError):
                scan.build_profile_image(
                    Path(temporary),
                    'ghcr.io/kubeflow/kfp-profile-controller:master',
                    'c' * 40,
                )
            build.assert_not_called()
            self.assertIsNone(
                scan.build_profile_image(
                    Path(temporary), 'docker.io/alpine/k8s:1.37.3', 'c' * 40
                )
            )

    @unittest.skipUnless(
        importlib.util.find_spec('kfpr'),
        'Requires release tooling on PYTHONPATH',
    )
    def test_incomplete_alpine_release_warns_and_keeps_advisory(self) -> None:
        identifier = 'ALPINE-CVE-2026-38755'
        raw = report([(identifier, [])])
        item = raw['results'][0]['packages'][0]
        item['package'].update(name='busybox', ecosystem='Alpine:v3.24')
        affected = item['vulnerabilities'][0]['affected']
        affected[0]['package'].update(name='busybox', ecosystem='Alpine:v3.25')
        complete = copy.deepcopy(affected[0])
        complete['package']['ecosystem'] = 'Alpine:v3.24'
        raw['results'][0]['packages'].append(item)
        output = io.StringIO()
        with contextlib.redirect_stdout(output):
            comparison = scan.compare_reports(report([]), raw)
        self.assertEqual(comparison['new_in_candidate'], [[identifier]])
        self.assertEqual(comparison['candidate_occurrences'], 2)
        self.assertEqual(output.getvalue().count('::warning::'), 1)
        for detail in ('candidate', identifier, 'busybox', 'Alpine:v3.24'):
            self.assertIn(detail, output.getvalue())
        self.assertEqual(
            comparison['unknown_fixability'],
            [
                {
                    'side': 'candidate',
                    'id': identifier,
                    'package': 'busybox',
                    'missing_alpine_release': 'Alpine:v3.24',
                }
            ],
        )
        item['vulnerabilities'][0]['id'] = identifier + '%0A\r\n::error::test'
        with contextlib.redirect_stdout(io.StringIO()) as escaped:
            scan.compare_reports(raw, report([]))
        self.assertEqual(len(escaped.getvalue().splitlines()), 1)
        self.assertIn(r'%250A\r\n::error::test', escaped.getvalue())
        affected.append(complete)
        with contextlib.redirect_stdout(io.StringIO()) as clean:
            scan.compare_reports(raw, raw)
        self.assertNotIn('::warning::', clean.getvalue())

    @unittest.skipUnless(
        importlib.util.find_spec('kfpr'),
        'Requires release tooling on PYTHONPATH',
    )
    def test_transitive_aliases_deduplicate_across_both_reports(self):
        old = report([('GO-1', ['CVE-1']), ('GO-1', ['CVE-1']), ('OLD', [])])
        new = report([('GHSA-1', ['CVE-1', 'ALIAS']), ('NEW', [])])
        preserved = copy.deepcopy((old, new))
        comparison = scan.compare_reports(old, new)
        self.assertEqual(comparison['baseline_occurrences'], 3)
        self.assertEqual(comparison['baseline_advisory_groups'], 2)
        self.assertEqual(comparison['candidate_advisory_groups'], 2)
        self.assertEqual(comparison['absent_from_candidate'], [['OLD']])
        self.assertEqual(comparison['new_in_candidate'], [['NEW']])
        self.assertEqual(
            comparison['present_in_both'],
            [['ALIAS', 'CVE-1', 'GHSA-1', 'GO-1']],
        )
        self.assertEqual((old, new), preserved)

    @unittest.skipUnless(
        importlib.util.find_spec('kfpr'),
        'Requires release tooling on PYTHONPATH',
    )
    def test_invalid_report_does_not_look_like_no_findings(self):
        for invalid in ({}, {'results': []}, {'results': [{'source': {}}]}):
            with self.subTest(invalid=invalid), self.assertRaises(ValueError):
                scan.compare_reports(report([]), invalid)

    @unittest.skipUnless(
        importlib.util.find_spec('kfpr'),
        'Requires release tooling on PYTHONPATH',
    )
    def test_scan_binds_both_formats_to_same_immutable_id(self):
        image_id = 'sha256:' + 'a' * 64
        metadata = [
            {
                'Id': image_id,
                'Os': 'linux',
                'Architecture': 'amd64',
                'RepoDigests': ['registry/image@sha256:' + 'b' * 64],
            }
        ]
        envelopes = []

        def scanner(
            actual, platform, output, report_format, *, comparison_only
        ):
            self.assertTrue(comparison_only)
            self.assertEqual(actual, image_id)
            self.assertEqual(platform, 'linux/amd64')
            envelope = {'format': report_format, 'report': report([])}
            envelopes.append(envelope)
            (output / 'scan.json').write_text(json.dumps(envelope))

        with (
            tempfile.TemporaryDirectory() as temporary,
            mock.patch.object(
                scan, 'image_reference', return_value='registry/image:1'
            ),
            mock.patch.object(
                scan.subprocess,
                'check_output',
                side_effect=['c' * 40, json.dumps(metadata)],
            ),
            mock.patch.object(scan.subprocess, 'run') as pull,
            mock.patch('kfpr.osv_image_scan.scan_image', side_effect=scanner),
            mock.patch('kfpr.osv_image_scan.validate_report') as validate,
        ):
            subject, raw = scan.capture(
                Path(temporary), 'seaweedfs', Path(temporary) / 'out'
            )
            self.assertEqual(subject['image_id'], image_id)
            self.assertEqual(raw, report([]))
            pull.assert_called_once_with(
                [
                    'docker',
                    'pull',
                    '--platform',
                    'linux/amd64',
                    'registry/image:1',
                ],
                check=True,
            )
            self.assertEqual(
                validate.call_args_list,
                [
                    mock.call(
                        envelopes[0], image_id, 'json', comparison_only=True
                    ),
                    mock.call(
                        envelopes[1], image_id, 'sarif', comparison_only=True
                    ),
                ],
            )

    @unittest.skipUnless(
        importlib.util.find_spec('kfpr'),
        'Requires release tooling on PYTHONPATH',
    )
    def test_built_profile_scan_records_source_and_scans_immutable_id(self):
        image_id = 'sha256:' + 'a' * 64
        sha = 'c' * 40
        build = {
            'source_sha': sha,
            'image': f'kfp-profile-controller:compat-{sha}',
            'recipe_sha256': {
                'Dockerfile': 'd' * 64,
                'requirements.txt': 'e' * 64,
            },
        }
        metadata = [
            {
                'Id': image_id,
                'Os': 'linux',
                'Architecture': 'amd64',
                'RepoDigests': [],
                'Config': {
                    'Labels': {'org.opencontainers.image.revision': sha}
                },
            }
        ]

        def scanner(
            actual, platform, output, report_format, *, comparison_only
        ):
            self.assertTrue(comparison_only)
            self.assertEqual(actual, image_id)
            (output / 'scan.json').write_text(
                json.dumps({'format': report_format, 'report': report([])})
            )

        with (
            tempfile.TemporaryDirectory() as temporary,
            mock.patch.object(
                scan,
                'image_reference',
                return_value='ghcr.io/kubeflow/kfp-profile-controller:master',
            ),
            mock.patch.object(
                scan, 'build_profile_image', return_value=build
            ) as build_image,
            mock.patch.object(
                scan.subprocess,
                'check_output',
                side_effect=[sha, json.dumps(metadata)],
            ),
            mock.patch.object(scan.subprocess, 'run') as pull,
            mock.patch('kfpr.osv_image_scan.scan_image', side_effect=scanner),
            mock.patch('kfpr.osv_image_scan.validate_report'),
        ):
            subject, _ = scan.capture(
                Path(temporary), 'profile-controller', Path(temporary) / 'out'
            )
            self.assertEqual(subject['build'], build)
            self.assertEqual(subject['image_id'], image_id)
            self.assertEqual(subject['repo_digests'], [])
            build_image.assert_called_once()
            pull.assert_not_called()

    @unittest.skipUnless(
        importlib.util.find_spec('kfpr'),
        'Requires release tooling on PYTHONPATH',
    )
    def test_scan_validation_failure_stops_comparison(self):
        image_id = 'sha256:' + 'a' * 64
        metadata = [
            {
                'Id': image_id,
                'Os': 'linux',
                'Architecture': 'amd64',
                'RepoDigests': ['registry/image@sha256:' + 'b' * 64],
            }
        ]
        with (
            tempfile.TemporaryDirectory() as temporary,
            mock.patch.object(
                scan, 'image_reference', return_value='registry/image:1'
            ),
            mock.patch.object(
                scan.subprocess,
                'check_output',
                side_effect=['c' * 40, json.dumps(metadata)],
            ),
            mock.patch.object(scan.subprocess, 'run'),
            mock.patch(
                'kfpr.osv_image_scan.scan_image',
                side_effect=ValueError('incomplete extraction'),
            ),
        ):
            with self.assertRaisesRegex(ValueError, 'incomplete extraction'):
                scan.capture(
                    Path(temporary), 'seaweedfs', Path(temporary) / 'out'
                )
            self.assertTrue((Path(temporary) / 'out/subject.json').is_file())
            self.assertFalse((Path(temporary) / 'out/sarif').exists())


if __name__ == '__main__':
    unittest.main()
