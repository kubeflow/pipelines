"""Publish SDK dependencies before dependents and resume partial releases."""

import io
import json
import unittest
import urllib.error
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest import mock

from kfpr import core, downstream, steps

PACKAGES = ['kfp-pipeline-spec', 'kfp-server-api', 'kfp', 'kfp-kubernetes']
SHA = 'a' * 40
KFP_LOCAL_WHEELS = [
    'kfp_local-2.17.3-py3-none-manylinux_2_28_x86_64.whl',
    'kfp_local-2.17.3-py3-none-manylinux_2_28_aarch64.whl',
    'kfp_local-2.17.3-py3-none-macosx_13_0_x86_64.whl',
    'kfp_local-2.17.3-py3-none-macosx_13_0_arm64.whl',
]


class SDKPublicationTest(unittest.TestCase):
    def setUp(self):
        directory = TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        root = Path(directory.name)
        self.runner = mock.Mock(spec=core.CommandRunner, dry_run=False)
        self.context = core.ReleaseContext(
            root=root,
            state=core.ReleaseState(root / 'state.json'),
            runner=self.runner,
            metadata=core.ReleaseMetadata.from_version('patch', '2.17.3'),
            fork_remote='origin',
            include_backend=True,
            include_sdk=True,
        )
        self.context.state.answers['release_sha'] = SHA
        self.metadata = self.enterContext(
            mock.patch.object(
                downstream,
                '_requirements',
                return_value=('kubeflow', ['kfp>=2.17,<2.18']),
            )
        )
        self.available = set()
        # Platforms whose wheel is missing on PyPI.
        self.missing_wheels = list(steps.KFP_LOCAL_PLATFORMS)
        self.events = []
        for name in (
            'qualification.require_qualification',
            '_ensure_release_tag',
        ):
            patcher = mock.patch('kfpr.steps.' + name)
            patcher.start()
            self.addCleanup(patcher.stop)

        def dispatch(command):
            package = next(
                arg.removeprefix('packages=')
                for arg in command
                if arg.startswith('packages=')
            )
            self.events.append(('dispatch', package))
            self.assertNotIn(package, self.available)
            self.assertEqual(command[command.index('--ref') + 1], 'sdk-2.17.3')
            if package == 'kfp' and 'kfp-local' not in self.unpublished:
                self.assertTrue(set(PACKAGES[:2]) <= self.available)
            if package == 'kfp' and 'kfp-local' in self.unpublished:
                # The SDK's "local" extra needs exactly this version.
                self.assertIn('kfp-local', self.available)
            if package == 'kfp-kubernetes':
                self.assertIn('kfp', self.available)

        self.runner.run.side_effect = dispatch

    def run_publication(
        self, consolidated=False, wait=None, watch_error=None, local=False
    ):
        self.unpublished = {'kfp-local'} if local else set()

        def available(version, packages):
            self.assertEqual(version, '2.17.3')
            self.assertEqual(len(packages), 1)
            self.events.append(('available', packages[0]))
            self.available.update(packages)
            return []

        with (
            mock.patch.object(
                steps, '_sdk_release_is_consolidated', return_value=consolidated
            ),
            mock.patch.object(
                steps, '_sdk_release_has_kfp_local', return_value=local
            ),
            mock.patch.object(
                steps,
                '_missing_kfp_local_wheels',
                side_effect=lambda version: (
                    [] if 'kfp-local' in self.available else self.missing_wheels
                ),
            ),
            mock.patch.object(
                steps,
                '_is_pypi_version_published',
                side_effect=lambda package, version: package in self.available,
            ),
            mock.patch.object(
                steps, '_wait_for_pypi_packages', side_effect=wait or available
            ),
            mock.patch.object(
                steps, 'watch_latest_workflow_run', side_effect=watch_error
            ) as watch,
        ):
            steps.step_publish_sdks(self.context)
        for call in watch.call_args_list:
            self.assertEqual(call.kwargs, {'expected_sha': SHA})
            self.assertEqual(
                call.args, (self.runner, 'publish-packages.yml', 'sdk-2.17.3')
            )
        self.assertEqual(watch.call_count, self.runner.run.call_count)

    def test_split_dependencies_are_public_before_dependent_dispatch(self):
        self.run_publication()
        self.assertEqual(
            self.events,
            [
                (event, package)
                for package in PACKAGES
                for event in ('dispatch', 'available')
            ],
        )

    def test_partial_release_publishes_only_missing_kubernetes(self):
        self.available.update(PACKAGES[:3])
        self.run_publication()
        self.assertEqual(
            self.events,
            [('dispatch', 'kfp-kubernetes'), ('available', 'kfp-kubernetes')],
        )

    def test_complete_release_dispatches_nothing(self):
        self.available.update(PACKAGES)
        self.run_publication()
        self.runner.run.assert_not_called()

    def test_unified_release_publishes_only_kfp(self):
        self.runner.run.side_effect = lambda command: self.events.append(
            (
                'dispatch',
                next(arg for arg in command if arg.startswith('packages=')),
            )
        )
        self.run_publication(consolidated=True)
        self.assertEqual(
            self.events, [('dispatch', 'packages=kfp'), ('available', 'kfp')]
        )

    def test_missing_dependency_stops_before_dependent_dispatch(self):
        with self.assertRaisesRegex(
            RuntimeError, 'PyPI packages are still missing'
        ):
            self.run_publication(wait=lambda version, packages: packages)
        self.assertEqual(self.events, [('dispatch', 'kfp-pipeline-spec')])

    def test_workflow_failure_stops_and_resume_skips_published_packages(self):
        with self.assertRaisesRegex(RuntimeError, 'workflow failed'):
            self.run_publication(watch_error=RuntimeError('workflow failed'))
        self.assertEqual(self.events, [('dispatch', 'kfp-pipeline-spec')])
        # An upload may finish even when a subsequent workflow step fails.
        self.available.add('kfp-pipeline-spec')
        self.events.clear()
        self.runner.run.reset_mock()
        self.run_publication()
        self.assertEqual(
            self.events,
            [
                (event, package)
                for package in PACKAGES[1:]
                for event in ('dispatch', 'available')
            ],
        )

    def test_kfp_local_is_public_before_the_sdk_that_asks_for_it(self):
        self.run_publication(consolidated=True, local=True)
        self.assertEqual(
            self.events,
            [
                (event, package)
                for package in ('kfp-local', 'kfp')
                for event in ('dispatch', 'available')
            ],
        )

    def test_published_kfp_local_is_not_dispatched_again(self):
        self.available.add('kfp-local')
        self.run_publication(consolidated=True, local=True)
        self.assertEqual(
            self.events, [('dispatch', 'kfp'), ('available', 'kfp')]
        )

    def test_partly_published_kfp_local_stops_before_any_dispatch(self):
        # Dispatching again would fail: PyPI refuses existing files.
        self.missing_wheels = ['macOS x86_64']
        with self.assertRaisesRegex(
            RuntimeError,
            'kfp-local 2.17.3 is on PyPI without its wheels for: '
            'macOS x86_64.*[Rr]erun the failed jobs',
        ):
            self.run_publication(consolidated=True, local=True)
        self.assertEqual(self.events, [])
        self.runner.run.assert_not_called()

    def test_arbitrary_equality_operand_is_not_printed(self) -> None:
        self.metadata.return_value = ('kubeflow', ['kfp===opaque-value'])
        with mock.patch('sys.stdout', new_callable=io.StringIO) as output:
            downstream.check_sdk(self.context, publishing=False)
        self.assertNotIn('opaque-value', output.getvalue())
        self.assertIn('Arbitrary equality', output.getvalue())

    def test_sdk_notes_update_targets_only_reviewed_release(self) -> None:
        original = '["sdk-2.17.3",true,"now","reviewed"]'
        for release_id, snapshot in (
            ('42', original),
            ('43', original),
            ('42', '["sdk-2.17.3",true,"now","edited"]'),
            ('42', '["sdk-2.17.3",false,"now","reviewed"]'),
        ):
            with (
                self.subTest(snapshot=snapshot),
                mock.patch.object(steps, 'prompt_choice', return_value='r'),
                mock.patch.object(steps, '_sdk_release_is_consolidated'),
                mock.patch.object(steps, '_notes_range'),
                mock.patch.object(steps, '_verify_release_target'),
                mock.patch.object(
                    steps,
                    '_release_notes_preview',
                    return_value=Path('notes.md'),
                ),
                mock.patch.object(steps, '_require_release_notes_review'),
            ):
                self.runner.run.reset_mock()
                self.runner.run.side_effect = None
                self.runner.run.return_value.returncode = 0
                self.runner.capture.side_effect = [
                    '42',
                    original,
                    release_id,
                    snapshot,
                ]
                if snapshot == original and release_id == '42':
                    steps.step_create_sdk_release(self.context)
                    self.runner.run.assert_called_with(
                        [
                            'gh',
                            'api',
                            '--method',
                            'PATCH',
                            f'repos/{steps.REPO}/releases/42',
                            '--field',
                            'body=@notes.md',
                            '--silent',
                        ]
                    )
                    self.assertEqual(self.runner.run.call_count, 2)
                else:
                    with self.assertRaisesRegex(ValueError, 'release changed'):
                        steps.step_create_sdk_release(self.context)
                    self.assertEqual(self.runner.run.call_count, 1)

    def test_reuse_reviews_notes_without_publication_warning(self) -> None:
        self.runner.run.side_effect = None
        self.runner.run.return_value.returncode = 0
        self.metadata.return_value = ('kubeflow', ['kfp<2.17'])
        self.runner.capture.side_effect = [
            '42',
            '["sdk-2.17.3",true,"now","notes"]',
        ]
        with (
            mock.patch.object(steps, 'prompt_choice', return_value='u'),
            mock.patch.object(steps, '_require_release_notes_review') as review,
            mock.patch('builtins.input', return_value='n'),
        ):
            steps.step_create_sdk_release(self.context)
        self.metadata.assert_not_called()
        lookup, snapshot = self.runner.capture.call_args_list
        self.assertEqual(
            lookup.args[0][:4], ['gh', 'release', 'view', 'sdk-2.17.3']
        )
        self.assertIn('databaseId', lookup.args[0])
        self.assertEqual(snapshot.args[0][2], f'repos/{steps.REPO}/releases/42')
        review.assert_called_once_with(
            self.context, 'sdk', reuse_published=True
        )
        self.runner.run.assert_called_once_with(
            ['gh', 'release', 'view', 'sdk-2.17.3', '--repo', steps.REPO],
            check=False,
        )

    def test_declining_blocks_every_sdk_publication_entry_point(self):
        self.context.metadata = core.ReleaseMetadata.from_version(
            'minor', '2.18.0'
        )
        self.context.state.mark_done('create-sdk-tag')
        for handler in (
            steps.step_create_sdk_tag,
            steps.step_publish_sdks,
            steps.step_create_sdk_release,
        ):
            with (
                self.subTest(handler=handler),
                mock.patch('builtins.input', return_value=''),
            ):
                if handler is steps.step_create_sdk_release:
                    self.runner.run.side_effect = None
                    self.runner.run.return_value.returncode = 1
                with self.assertRaises(SystemExit):
                    handler(self.context)
                steps._ensure_release_tag.assert_not_called()
                if handler is steps.step_create_sdk_release:
                    self.runner.run.assert_called_once_with(
                        [
                            'gh',
                            'release',
                            'view',
                            'sdk-2.18.0',
                            '--repo',
                            steps.REPO,
                        ],
                        check=False,
                    )
                else:
                    self.runner.run.assert_not_called()

    def test_acknowledgment_allows_publish_but_changed_warning_prompts_again(
        self,
    ):
        self.metadata.return_value = ('kubeflow', ['kfp<2.17'])
        with mock.patch('builtins.input', side_effect=['y', 'n']) as answer:
            steps.step_create_sdk_tag(self.context)
            self.run_publication()
            self.assertEqual(self.available, set(PACKAGES))
            answer.assert_called_once()
            self.metadata.return_value = ('kubeflow', ['kfp<2.16'])
            self.runner.run.side_effect = None
            self.runner.run.reset_mock()
            self.runner.run.return_value.returncode = 0
            self.runner.capture.side_effect = [
                '42',
                '["sdk-2.17.3",false,"now","notes"]',
            ]
            with (
                mock.patch.object(steps, 'prompt_choice', return_value='r'),
                self.assertRaises(SystemExit),
            ):
                steps.step_create_sdk_release(self.context)
            self.runner.run.assert_called_once_with(
                ['gh', 'release', 'view', 'sdk-2.17.3', '--repo', steps.REPO],
                check=False,
            )
        self.assertEqual(self.metadata.call_count, 6)
        self.assertEqual(self.context.state.answers, {'release_sha': SHA})

    def test_unverifiable_metadata_explains_constraint_failure(self) -> None:
        self.metadata.side_effect = [
            ('PyPI', []),
            ('main', ['kfp; python_version > "3.11"']),
        ]
        with mock.patch('sys.stdout', new_callable=io.StringIO) as output:
            downstream.check_sdk(self.context, publishing=False)
        self.assertIn('No KFP requirement', output.getvalue())
        self.assertIn('Conditional KFP requirement', output.getvalue())

    def test_unavailable_metadata_requires_acknowledgment(self):
        self.metadata.side_effect = [TimeoutError(), ('main', ['kfp>=2.17'])]
        with (
            mock.patch('builtins.input', return_value='n'),
            self.assertRaises(SystemExit),
        ):
            self.run_publication()
        self.runner.run.assert_not_called()

    def test_preflight_warns_without_prompting_and_skips_backend_only(self):
        self.runner.run.side_effect = None
        self.runner.capture.return_value = ''
        self.metadata.return_value = ('kubeflow', ['kfp<2.17'])
        with (
            mock.patch('sys.stdout', new_callable=io.StringIO) as output,
            mock.patch('builtins.input') as answer,
        ):
            steps.step_preflight(self.context)
            self.assertIn('WARNING', output.getvalue())
            self.assertIn('2.17.3', output.getvalue())
            answer.assert_not_called()
            self.context.include_sdk = False
            steps.step_preflight(self.context)
            self.context.include_sdk = True
            self.runner.dry_run = True
            steps.step_create_sdk_tag(self.context)
        self.assertEqual(self.metadata.call_count, 2)


class KfpLocalOnPyPITest(unittest.TestCase):
    def release(self, filenames):
        body = json.dumps({'urls': [{'filename': name} for name in filenames]})
        response = io.BytesIO(body.encode())
        response.status = 200
        return mock.patch('urllib.request.urlopen', return_value=response)

    def test_release_with_every_platform_misses_nothing(self):
        with self.release(KFP_LOCAL_WHEELS) as urlopen:
            self.assertEqual(steps._missing_kfp_local_wheels('2.17.3'), [])
        self.assertEqual(
            urlopen.call_args.args[0].full_url,
            'https://pypi.org/pypi/kfp-local/2.17.3/json',
        )
        with self.release(KFP_LOCAL_WHEELS):
            self.assertTrue(
                steps._is_pypi_version_published('kfp-local', '2.17.3')
            )

    def test_release_names_the_platforms_it_has_no_wheel_for(self):
        with self.release(KFP_LOCAL_WHEELS[:2]):
            self.assertEqual(
                steps._missing_kfp_local_wheels('2.17.3'),
                ['macOS x86_64', 'macOS arm64'],
            )
        # The SDK must wait until every platform is published.
        with self.release(KFP_LOCAL_WHEELS[:2]):
            self.assertFalse(
                steps._is_pypi_version_published('kfp-local', '2.17.3')
            )

    def test_version_that_is_not_on_pypi_misses_every_platform(self):
        missing = urllib.error.HTTPError('url', 404, 'Not Found', {}, None)
        with mock.patch('urllib.request.urlopen', side_effect=missing):
            self.assertEqual(
                steps._missing_kfp_local_wheels('2.17.3'),
                list(steps.KFP_LOCAL_PLATFORMS),
            )

    def test_tag_has_kfp_local_when_it_has_its_directory(self):
        runner = mock.Mock(spec=core.CommandRunner, dry_run=False)
        context = core.ReleaseContext(
            root=Path('.'),
            state=core.ReleaseState(Path('state.json')),
            runner=runner,
            metadata=core.ReleaseMetadata.from_version('minor', '3.1.0'),
            fork_remote='origin',
            include_backend=False,
            include_sdk=True,
        )
        for listing, expected in (
            ('backend\nlocal\nsdk', True),
            ('backend\nsdk', False),
        ):
            with self.subTest(listing=listing):
                runner.capture.return_value = listing
                self.assertEqual(
                    steps._sdk_release_has_kfp_local(context), expected
                )
        self.assertEqual(
            runner.capture.call_args.args[0],
            [
                'gh',
                'api',
                'repos/kubeflow/pipelines/contents?ref=sdk-3.1.0',
                '--jq',
                '.[].name',
            ],
        )


class DownstreamMetadataTest(unittest.TestCase):
    def test_published_extra_and_main_checked_independently(self):
        pypi = {
            'info': {
                'version': '0.5.0',
                'requires_dist': [
                    'requests',
                    'kfp<2; extra == "other"',
                    'kfp[kubernetes]>=2.17,<2.18; extra == "pipelines"',
                ],
            }
        }
        main = b'[project.optional-dependencies]\npipelines = ["kfp[kubernetes]>=2.17,<2.19"]'
        with mock.patch(
            'urllib.request.urlopen',
            side_effect=[
                io.BytesIO(json.dumps(pypi).encode()),
                io.BytesIO(main),
            ],
        ) as fetch:
            source, requirements = downstream._requirements(downstream.PYPI)
            self.assertIn('0.5.0', source)
            self.assertIn('2.17.3', downstream._constraint(requirements))
            self.assertNotIn('2.18.0', downstream._constraint(requirements))
            _, requirements = downstream._requirements(downstream.MAIN)
            self.assertIn('2.18.0', downstream._constraint(requirements))
            self.assertEqual(fetch.call_count, 2)

    def test_unverifiable_constraints(self):
        for requirements in (
            None,
            [],
            ['kfp-server-api'],
            ['kfp @ https://example.com/kfp'],
            ['kfp; python_version > "3.11"'],
        ):
            with (
                self.subTest(requirements=requirements),
                self.assertRaises(ValueError),
            ):
                downstream._constraint(requirements)
