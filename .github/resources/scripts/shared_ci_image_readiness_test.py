"""One source-bound image readiness result fans out safely to workflow
lanes."""

import contextlib
import copy
import io
import json
import tempfile
import unittest
from datetime import datetime
from pathlib import Path
from unittest import mock

import shared_ci_images as shared
import yaml
from shared_ci_images_test import FakeAPI, identity

ROOT = Path(__file__).resolve().parents[3]
READY_WORKFLOW = './.github/workflows/shared-ci-images-ready.yml'
READY_OUTPUT = '${{ needs.image-artifacts-ready.outputs.state }}'
NESTED_WORKFLOW = './.github/workflows/e2e-nested.yml'
CONSUMERS = {
    NESTED_WORKFLOW: 'image_ready_state',
    './.github/actions/deploy': 'image_ready_state',
    './.github/actions/shared-ci-images': 'ready-state',
}


class ReadinessStateTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.directory = Path(self.temp.name)
        self.consumer = identity(20)
        self.api = FakeAPI(identity())
        self.api.images('amd64', self.directory)
        self.api.runtime(self.directory)
        self.path = self.directory / 'state.json'

    def prepare(self):
        return shared.resolve(
            self.api,
            self.consumer,
            'amd64',
            'all',
            self.path,
            timeout=10,
            poll=1,
        )

    def test_eight_lanes_share_one_readiness_metadata_pass(self):
        with (
            mock.patch.object(self.api, 'runs', wraps=self.api.runs) as runs,
            mock.patch.object(self.api, 'run', wraps=self.api.run) as run,
            mock.patch.object(
                self.api, 'artifacts', wraps=self.api.artifacts
            ) as artifacts,
        ):
            for lane in range(8):
                path = self.directory / f'old-lane-{lane}.json'
                for kind in ('runtime', 'images'):
                    shared.resolve(self.api, self.consumer, 'amd64', kind, path)
            baseline = runs.call_count + run.call_count + artifacts.call_count
            self.assertEqual(baseline, 48)
            for request in (runs, run, artifacts):
                request.reset_mock()
            state = self.prepare()
            for lane in range(8):
                for kind in ('runtime', 'images'):
                    imported = shared.import_ready_state(
                        json.dumps(state), self.consumer, 'amd64', kind
                    )
                    shared.emit_outputs(
                        self.directory / f'out-{lane}', imported, kind
                    )
            self.assertEqual(runs.call_count, 1)
            self.assertEqual(run.call_count, 1)
            self.assertEqual(artifacts.call_count, 1)
            # Each archive is still checked against fresh metadata after download.
            shared.verify(
                self.api,
                imported,
                self.consumer,
                self.directory,
                'flat',
                'images',
            )
            self.assertEqual(artifacts.call_count, 2)
            self.assertEqual(run.call_count, 2)

    def test_combined_readiness_waits_for_runtime_as_well_as_branch_images(
        self,
    ):
        runtime_id = next(
            k
            for k, a in self.api.items.items()
            if a['name'].startswith('runtime-base-images')
        )
        runtime = self.api.items.pop(runtime_id)
        now = [0]

        def sleep(seconds):
            now[0] += seconds
            self.api.items[runtime_id] = runtime

        state = shared.resolve(
            self.api,
            self.consumer,
            'amd64',
            'all',
            self.path,
            timeout=10,
            poll=1,
            clock=lambda: now[0],
            sleep=sleep,
        )
        self.assertEqual(now[0], 1)
        self.assertEqual(set(state['sets']), {'runtime', 'images'})
        self.assertEqual(len(state['sets']['images']), len(shared.IMAGES))
        self.assertEqual(
            set(state['sets']['runtime'][0]['files']),
            {'runtime-base-images.tar', 'modelcar.tar'},
        )

    def test_optional_viewer_readiness_preserves_complete_pinned_sets(self):
        self.api.add('ci-images-amd64-attempt-1')
        self.api.bundle('tensorboard', 'amd64', self.directory)
        output = self.directory / 'viewer-readiness-output'
        api = self.api

        class FakeGitHub:
            def __new__(cls, repository):
                return api

        with (
            mock.patch.object(
                shared, 'environment_identity', return_value=self.consumer
            ),
            mock.patch.object(shared, 'GitHub', FakeGitHub),
            mock.patch(
                'sys.argv',
                [
                    'shared_ci_images.py',
                    'prepare',
                    '--architecture',
                    'amd64',
                    '--include-tensorboard',
                    '--state',
                    str(self.path),
                    '--output',
                    str(output),
                ],
            ),
        ):
            self.assertEqual(shared.main(), 0)
        value = output.read_text().strip().split('=', 1)[1]
        for kind in ('all', 'tensorboard'):
            imported = shared.import_ready_state(
                value, self.consumer, 'amd64', kind
            )
            self.assertEqual(
                set(imported['sets']), {'images', 'runtime', 'tensorboard'}
            )
            self.assertEqual(imported['identity'], identity())
        state = json.loads(value)
        del state['sets']['tensorboard']
        with self.assertRaisesRegex(
            shared.InvalidEvidence, 'missing the selected set'
        ):
            shared.import_ready_state(
                json.dumps(state), self.consumer, 'amd64', 'tensorboard'
            )

    def test_cli_passes_readiness_output_to_a_retried_consumer(self):
        self.api.add('ci-images-amd64-attempt-1')
        output = self.directory / 'ready-output'
        api = self.api

        class FakeGitHub:
            def __new__(cls, repository):
                return api

        with (
            mock.patch.object(
                shared, 'environment_identity', return_value=self.consumer
            ),
            mock.patch.object(shared, 'GitHub', FakeGitHub),
            mock.patch(
                'sys.argv',
                [
                    'shared_ci_images.py',
                    'prepare',
                    '--architecture',
                    'amd64',
                    '--state',
                    str(self.path),
                    '--output',
                    str(output),
                ],
            ),
        ):
            self.assertEqual(shared.main(), 0)
        name, value = output.read_text().strip().split('=', 1)
        self.assertEqual(name, 'state')
        retry = dict(self.consumer, run_attempt=2)
        imported_path = self.directory / 'retried-state'
        imported_output = self.directory / 'download-output'
        with (
            mock.patch.object(
                shared, 'environment_identity', return_value=retry
            ),
            mock.patch.object(shared, 'GitHub', FakeGitHub),
            mock.patch.object(
                api, 'runs', side_effect=AssertionError('rediscovery')
            ),
            mock.patch.object(api, 'run', wraps=api.run) as live_run,
            mock.patch.object(
                api, 'artifacts', wraps=api.artifacts
            ) as inventory,
            mock.patch.dict('os.environ', {'SHARED_IMAGE_READY_STATE': value}),
            mock.patch(
                'sys.argv',
                [
                    'shared_ci_images.py',
                    'import-ready',
                    '--architecture',
                    'amd64',
                    '--kind',
                    'runtime',
                    '--state',
                    str(imported_path),
                    '--output',
                    str(imported_output),
                ],
            ),
        ):
            self.assertEqual(shared.main(), 0)
        live_run.assert_called_once_with(identity()['run_id'])
        inventory.assert_called_once_with(
            identity()['run_id'], require_complete=True
        )
        imported = shared.load_state(imported_path, retry, 'amd64')
        self.assertEqual(imported['identity'], identity())
        self.assertIn('artifact-ids=', imported_output.read_text())
        self.assertIn('modelcar.tar', imported_output.read_text())

    def test_old_readiness_cannot_publish_download_ids_for_an_expired_or_missing_pin(
        self,
    ):
        self.api.current_run.update(
            status='completed',
            conclusion='success',
            run_started_at='2026-12-01T00:00:00Z',
        )
        state = self.prepare()
        retry = dict(self.consumer, run_attempt=2)
        record = state['sets']['runtime'][0]
        original = self.api.items[record['artifact_id']]
        original['created_at'] = '2026-12-01T00:01:00Z'
        observed = datetime.fromisoformat(
            '2026-12-01T00:10:00+00:00'
        ).timestamp()
        for reason in ('missing', 'expired'):
            with self.subTest(reason=reason):
                if reason == 'missing':
                    self.api.items.pop(record['artifact_id'])
                else:
                    self.api.items[record['artifact_id']] = dict(
                        original, expired=True
                    )
                output = self.directory / (reason + '.out')
                state_file = self.directory / (reason + '.state')
                errors = io.StringIO()
                with (
                    mock.patch.object(
                        shared, 'environment_identity', return_value=retry
                    ),
                    mock.patch.object(shared, 'GitHub', return_value=self.api),
                    mock.patch.dict(
                        'os.environ',
                        {'SHARED_IMAGE_READY_STATE': json.dumps(state)},
                    ),
                    mock.patch(
                        'sys.argv',
                        [
                            'shared_ci_images.py',
                            'import-ready',
                            '--architecture',
                            'amd64',
                            '--kind',
                            'runtime',
                            '--state',
                            str(state_file),
                            '--output',
                            str(output),
                        ],
                    ),
                    mock.patch.object(
                        shared.time, 'time', return_value=observed
                    ),
                    contextlib.redirect_stderr(errors),
                ):
                    self.assertEqual(shared.main(), 1)
                self.assertFalse(state_file.exists())
                self.assertFalse(output.exists())
                marker = next(
                    line
                    for line in errors.getvalue().splitlines()
                    if 'title=KFP shared image artifact unavailable' in line
                )
                self.assertEqual(
                    json.loads(marker.split('::', 2)[2]),
                    {
                        'version': 1,
                        'producer': state['identity'],
                        'consumer': retry,
                        'architecture': 'amd64',
                        'reason': reason,
                        'artifact_id': record['artifact_id'],
                        'artifact_name': record['artifact_name'],
                    },
                )
                detail = next(
                    line
                    for line in errors.getvalue().splitlines()
                    if line.startswith('Shared image retry preflight ')
                )
                sample = json.loads(
                    detail.removeprefix('Shared image retry preflight ')
                )
                self.assertEqual(sample['producer_attempt_age_seconds'], 600)
                self.assertEqual(
                    sample['artifact_age_seconds'],
                    540 if reason == 'expired' else None,
                )

    def test_one_healthy_preflight_per_runner_and_fresh_failed_transfer_diagnosis(
        self,
    ):
        self.api.current_run.update(status='completed', conclusion='success')
        state = self.prepare()
        value = json.dumps(state)
        retry = dict(self.consumer, run_attempt=2)
        cache = self.directory / 'preflight'
        with (
            mock.patch.object(
                self.api, 'artifacts', wraps=self.api.artifacts
            ) as artifacts,
            mock.patch.object(self.api, 'run', wraps=self.api.run) as run,
        ):
            for kind in ('runtime', 'images'):
                shared.import_ready_state(
                    value, retry, 'amd64', kind, api=self.api, retry_cache=cache
                )
            artifacts.assert_called_once_with(
                state['identity']['run_id'], require_complete=True
            )
            run.assert_called_once_with(state['identity']['run_id'])
            shared.import_ready_state(
                value,
                dict(retry, run_attempt=3),
                'amd64',
                'images',
                api=self.api,
                retry_cache=cache,
            )
            self.assertEqual(artifacts.call_count, 2)
            record = state['sets']['runtime'][0]
            del self.api.items[record['artifact_id']]
            errors = io.StringIO()
            # Readiness may also have succeeded in this very retry attempt.
            value = json.dumps(dict(state, consumer=retry))
            with (
                mock.patch.object(
                    shared, 'environment_identity', return_value=retry
                ),
                mock.patch.object(shared, 'GitHub', return_value=self.api),
                mock.patch.dict(
                    'os.environ', {'SHARED_IMAGE_READY_STATE': value}
                ),
                mock.patch(
                    'sys.argv',
                    [
                        'shared_ci_images.py',
                        'diagnose-download',
                        '--architecture',
                        'amd64',
                        '--kind',
                        'runtime',
                    ],
                ),
                contextlib.redirect_stderr(errors),
            ):
                self.assertEqual(shared.main(), 1)
            self.assertEqual(artifacts.call_count, 3)
            self.assertIn(
                'title=KFP shared image artifact unavailable', errors.getvalue()
            )

    def queue_producer(self) -> tuple[FakeAPI, dict[str, object]]:
        branch = 'gh-readonly-queue/main/pr-7-candidate'
        ref = f'refs/heads/{branch}'
        source = identity()
        source.update(
            event='workflow_dispatch',
            ref=ref,
            pr=None,
            merge_group={
                'head_sha': source['source_sha'],
                'head_ref': ref,
                'base_sha': 'd' * 40,
                'base_ref': 'refs/heads/main',
            },
        )
        api = FakeAPI(source)
        api.current_run.update(
            head_branch=branch, status='completed', conclusion='success'
        )
        return api, source

    def test_queue_expiry_and_publication_timeout_warn_against_reruns(
        self,
    ) -> None:
        api, source = self.queue_producer()
        elapsed = 0.0

        def sleep(delay: float) -> None:
            nonlocal elapsed
            elapsed += delay

        with self.assertRaisesRegex(shared.InvalidEvidence, 'do not rerun'):
            shared.resolve(
                api,
                dict(source, run_id=20),
                'amd64',
                'runtime',
                self.path,
                timeout=120,
                poll=10,
                clock=lambda: elapsed,
                sleep=sleep,
            )
        self.assertEqual(elapsed, 60)
        api.runtime(self.directory)
        artifact = next(
            a
            for a in api.items.values()
            if a['name'].startswith('runtime-base-images')
        )
        artifact['expired'] = True
        with self.assertRaisesRegex(shared.InvalidEvidence, 'do not rerun'):
            shared.validate_artifact(artifact, source, artifact['name'])
        with self.assertRaisesRegex(shared.InvalidEvidence, 'do not rerun'):
            shared.named_artifact(api.items.values(), source, artifact['name'])

    def test_missing_queue_payload_keeps_recovery_advice_after_preflight(
        self,
    ) -> None:
        api, source = self.queue_producer()
        retry = dict(source, run_id=20, run_attempt=2)
        elapsed = 0.0

        def sleep(delay: float) -> None:
            nonlocal elapsed
            elapsed += delay

        errors = io.StringIO()
        with (
            contextlib.redirect_stderr(errors),
            self.assertRaises(shared.InvalidEvidence) as raised,
        ):
            shared.resolve(
                api,
                retry,
                'amd64',
                'runtime',
                self.path,
                timeout=120,
                poll=10,
                clock=lambda: elapsed,
                sleep=sleep,
            )
        self.assertIn('Pinned retry artifact', str(raised.exception))
        self.assertIn('do not rerun', str(raised.exception))
        self.assertEqual(
            errors.getvalue().count(
                'title=KFP shared image artifact unavailable'
            ),
            1,
        )

    def test_retried_readiness_classifies_only_payloads_with_validated_source(
        self,
    ):
        retry = dict(self.consumer, run_attempt=2)
        for failure in ('missing', 'expired', 'lost-source', 'late-upload'):
            with self.subTest(failure=failure):
                api = FakeAPI(identity())
                api.runtime(self.directory)
                api.current_run.update(status='completed', conclusion='success')
                record = next(
                    a
                    for a in api.items.values()
                    if a['name'].startswith('runtime-base-images')
                )
                if failure == 'expired':
                    record['expired'] = True
                elif failure == 'lost-source':
                    del api.items[1]
                else:
                    del api.items[record['id']]

                def listing(run_id, *, require_complete=False):
                    if failure == 'late-upload' and require_complete:
                        api.items[record['id']] = record
                    return list(api.items.values())

                elapsed = [0]

                def sleep(delay):
                    elapsed[0] += delay

                errors = io.StringIO()
                with (
                    mock.patch.object(api, 'artifacts', side_effect=listing),
                    contextlib.redirect_stderr(errors),
                    self.assertRaises(shared.InvalidEvidence),
                ):
                    shared.resolve(
                        api,
                        retry,
                        'amd64',
                        'runtime',
                        self.directory / failure,
                        timeout=120,
                        poll=10,
                        clock=lambda: elapsed[0],
                        sleep=sleep,
                    )
                markers = [
                    line
                    for line in errors.getvalue().splitlines()
                    if 'title=KFP shared image artifact unavailable' in line
                ]
                if failure in ('lost-source', 'late-upload'):
                    self.assertEqual(markers, [])
                else:
                    self.assertEqual(len(markers), 1)
                    evidence = json.loads(markers[0].split('::', 2)[2])
                    self.assertEqual(
                        evidence['artifact_id'],
                        record['id'] if failure == 'expired' else None,
                    )
                    self.assertEqual(evidence['artifact_name'], record['name'])
                    self.assertEqual(evidence['reason'], failure)
                    self.assertEqual(evidence['consumer'], retry)
                    self.assertEqual(evidence['producer'], api.source)
                self.assertEqual(elapsed[0], 0 if failure == 'expired' else 60)

    def test_invalid_or_racing_evidence_never_requests_an_image_rebuild(self):
        state = self.prepare()
        retry = dict(self.consumer, run_attempt=2)
        record = state['sets']['runtime'][0]
        original = self.api.items[record['artifact_id']]
        for producer_changes, artifact_changes in [
            ({'run_attempt': 2}, None),
            ({'status': 'completed', 'conclusion': 'failure'}, None),
            ({'path': '.github/workflows/unrelated.yml'}, None),
            ({'status': 'in_progress', 'conclusion': None}, None),
            ({}, {'expired': True, 'workflow_run': {}}),
            ({}, {'expired': 'true'}),
            ({}, {'id': 999}),
        ]:
            with self.subTest(
                producer=producer_changes, artifact=artifact_changes
            ):
                self.api.current_run.update(
                    status='completed', conclusion='success'
                )
                with (
                    mock.patch.dict(self.api.current_run, producer_changes),
                    mock.patch.object(
                        self.api,
                        'artifacts',
                        return_value=[]
                        if artifact_changes is None
                        else [dict(original, **artifact_changes)],
                    ),
                    contextlib.redirect_stderr(io.StringIO()) as errors,
                    self.assertRaises(shared.InvalidEvidence),
                ):
                    shared.import_ready_state(
                        json.dumps(state),
                        retry,
                        'amd64',
                        'runtime',
                        api=self.api,
                    )
                self.assertNotIn('::error', errors.getvalue())
        with (
            mock.patch.object(
                self.api,
                'artifacts',
                side_effect=shared.APIError('rate limited'),
            ),
            contextlib.redirect_stderr(io.StringIO()) as errors,
            self.assertRaises(shared.APIError),
        ):
            shared.import_ready_state(
                json.dumps(state), retry, 'amd64', 'runtime', api=self.api
            )
        self.assertNotIn('::error', errors.getvalue())

    def test_retry_uses_complete_artifact_listing_and_rejects_partial_pages(
        self,
    ):
        api = shared.GitHub('upstream/pipelines')
        for pages in (
            [],
            [{'artifacts': []}],
            [{'total_count': 1, 'artifacts': []}],
            [
                {'total_count': 1, 'artifacts': []},
                {'total_count': 0, 'artifacts': []},
            ],
        ):
            with (
                self.subTest(pages=pages),
                mock.patch.object(api, 'request', return_value=pages),
                self.assertRaisesRegex(
                    shared.InvalidEvidence,
                    'Incomplete retry artifact inventory',
                ),
            ):
                api.artifacts(10, require_complete=True)
        with mock.patch.object(
            api,
            'request',
            return_value=[
                {'total_count': 2, 'artifacts': [{'id': 41}]},
                {'total_count': 2, 'artifacts': [{'id': 42}]},
            ],
        ):
            self.assertEqual(
                api.artifacts(10, require_complete=True),
                [{'id': 41}, {'id': 42}],
            )

    def test_readiness_failure_never_publishes_a_state_output(self):
        self.api.current_run.update(status='completed', conclusion='failure')
        output = self.directory / 'outputs'
        api = self.api

        class FakeGitHub:
            def __new__(cls, repository):
                return api

        with (
            mock.patch.object(
                shared, 'environment_identity', return_value=self.consumer
            ),
            mock.patch.object(shared, 'GitHub', FakeGitHub),
            mock.patch(
                'sys.argv',
                [
                    'shared_ci_images.py',
                    'prepare',
                    '--architecture',
                    'amd64',
                    '--state',
                    str(self.path),
                    '--output',
                    str(output),
                ],
            ),
        ):
            self.assertEqual(shared.main(), 1)
        self.assertFalse(output.exists())

    def test_same_consumer_run_retry_reuses_readiness_without_changing_producer(
        self,
    ):
        state = self.prepare()
        retry = dict(self.consumer, run_attempt=2)
        imported = shared.import_ready_state(
            json.dumps(state), retry, 'amd64', 'images', api=self.api
        )
        self.assertEqual(imported['consumer'], retry)
        self.assertEqual(imported['identity'], identity())
        shared.verify(
            self.api, imported, retry, self.directory, 'flat', 'images'
        )
        self.api.current_run['run_attempt'] = 2
        with self.assertRaisesRegex(
            shared.InvalidEvidence, 'run_attempt mismatch'
        ):
            shared.verify(
                self.api, imported, retry, self.directory, 'flat', 'images'
            )

    def test_foreign_source_run_architecture_and_future_attempt_are_rejected(
        self,
    ):
        state = self.prepare()
        variants = [
            (dict(self.consumer, run_id=21), 'amd64'),
            (dict(self.consumer, source_sha='d' * 40), 'amd64'),
            (self.consumer, 'arm64'),
        ]
        for consumer, architecture in variants:
            with (
                self.subTest(consumer=consumer, architecture=architecture),
                self.assertRaises(shared.InvalidEvidence),
            ):
                shared.import_ready_state(
                    json.dumps(state), consumer, architecture, 'images'
                )
        state['consumer']['run_attempt'] = 2
        with self.assertRaises(shared.InvalidEvidence):
            shared.import_ready_state(
                json.dumps(state),
                dict(self.consumer, run_attempt=1),
                'amd64',
                'images',
            )

    def test_incomplete_or_mixed_readiness_is_rejected_before_download(self):
        state = self.prepare()
        variants = []
        missing = copy.deepcopy(state)
        missing['sets']['images'].pop()
        variants.append(missing)
        duplicate = copy.deepcopy(state)
        duplicate['sets']['images'][0] = duplicate['sets']['images'][1]
        variants.append(duplicate)
        mixed = copy.deepcopy(state)
        mixed['sets']['runtime'][0]['identity']['run_attempt'] = 2
        variants.append(mixed)
        unknown = copy.deepcopy(state)
        unknown['sets']['other'] = []
        variants.append(unknown)
        for value in variants:
            with (
                self.subTest(value=value),
                self.assertRaises(shared.InvalidEvidence),
            ):
                shared.import_ready_state(
                    json.dumps(value), self.consumer, 'amd64', 'images'
                )

    def test_imported_state_still_rejects_deleted_artifacts_and_failed_producer(
        self,
    ):
        state = self.prepare()
        imported = shared.import_ready_state(
            json.dumps(state), self.consumer, 'amd64', 'runtime'
        )
        runtime_id = imported['sets']['runtime'][0]['artifact_id']
        item = self.api.items.pop(runtime_id)
        with self.assertRaises(shared.InvalidEvidence):
            shared.verify(
                self.api,
                imported,
                self.consumer,
                self.directory,
                'flat',
                'runtime',
            )
        self.api.items[runtime_id] = item
        self.api.current_run.update(status='completed', conclusion='failure')
        with self.assertRaises(shared.InvalidEvidence):
            shared.verify(
                self.api,
                imported,
                self.consumer,
                self.directory,
                'flat',
                'runtime',
            )

    def test_arm_readiness_does_not_require_amd64_runtime(self):
        directory = self.directory / 'arm'
        directory.mkdir()
        api = FakeAPI(identity())
        api.images('arm64', directory)
        state = shared.resolve(api, self.consumer, 'arm64', 'images', self.path)
        imported = shared.import_ready_state(
            json.dumps(state), self.consumer, 'arm64', 'images'
        )
        self.assertEqual(set(imported['sets']), {'images'})
        shared.verify(api, imported, self.consumer, directory, 'flat')


class ReadinessWorkflowTest(unittest.TestCase):
    def test_download_diagnosis_runs_only_for_failed_transfer_on_retry(self):
        steps = yaml.safe_load(
            (ROOT / '.github/actions/shared-ci-images/action.yml').read_text()
        )['runs']['steps']
        download = next(step for step in steps if step.get('id') == 'download')
        diagnosis = next(
            step for step in steps if 'diagnose-download' in step.get('run', '')
        )
        self.assertIn('download-artifact-with-retry', download['uses'])
        self.assertLess(steps.index(download), steps.index(diagnosis))
        self.assertEqual(
            diagnosis['if'],
            "failure() && steps.download.outcome == 'failure' && github.run_attempt > 1 && inputs.ready-state != ''",
        )

    def test_every_consumer_is_guarded_by_one_successful_readiness_job(self):
        callers = 0
        consumers = 0
        for path in (ROOT / '.github/workflows').glob('*.y*ml'):
            workflow = yaml.safe_load(path.read_text())
            jobs = workflow['jobs']
            consuming = {
                name: [
                    s
                    for s in [job, *job.get('steps', [])]
                    if s.get('uses') in CONSUMERS
                ]
                for name, job in jobs.items()
            }
            consuming = {
                name: steps for name, steps in consuming.items() if steps
            }
            if f'./{path.relative_to(ROOT)}' == NESTED_WORKFLOW:
                # Both attempts must use the caller's exact producer state.
                self.assertEqual(set(consuming), {'initial', 'replacement'})
                for steps in consuming.values():
                    self.assertEqual(len(steps), 1)
                    self.assertEqual(
                        steps[0]['with']['image_ready_state'],
                        '${{ inputs.image_ready_state }}',
                    )
                continue
            if not consuming:
                continue
            callers += 1
            ready_jobs = [
                name
                for name, job in jobs.items()
                if job.get('uses') == READY_WORKFLOW
            ]
            self.assertEqual(ready_jobs, ['image-artifacts-ready'], path.name)
            ready = jobs['image-artifacts-ready']
            self.assertNotIn('strategy', ready)
            self.assertNotIn('continue-on-error', ready)
            for name, steps in consuming.items():
                consumers += 1
                with self.subTest(workflow=path.name, job=name):
                    job = jobs[name]
                    self.assertEqual(job['needs'], 'image-artifacts-ready')
                    self.assertNotIn('always()', job.get('if', ''))
                    self.assertNotIn('!cancelled()', job.get('if', ''))
                    for step in steps:
                        self.assertEqual(
                            step['with'][CONSUMERS[step['uses']]], READY_OUTPUT
                        )
            self.assertNotIn('if', ready)
            events = workflow.get('on', workflow.get(True))
            self.assertIn(
                '.github/workflows/shared-ci-images-ready.yml',
                events['pull_request']['paths'],
            )
        self.assertEqual(callers, 10)
        self.assertEqual(consumers, 18)

    def test_readiness_propagates_failure_and_consumers_keep_safe_default(self):
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/shared-ci-images-ready.yml').read_text()
        )
        self.assertEqual(set(workflow['jobs']), {'ready'})
        ready = workflow['jobs']['ready']
        resolve = next(
            step for step in ready['steps'] if step.get('id') == 'resolve'
        )
        self.assertNotIn('continue-on-error', ready)
        self.assertNotIn('continue-on-error', resolve)
        self.assertIn('shared_ci_images.py prepare', resolve['run'])
        self.assertEqual(
            ready['outputs']['state'], '${{ steps.resolve.outputs.state }}'
        )
        deploy = yaml.safe_load(
            (ROOT / '.github/actions/deploy/action.yml').read_text()
        )
        self.assertEqual(deploy['inputs']['image_ready_state']['default'], '')
        for step in deploy['runs']['steps']:
            if step.get('uses') == './.github/actions/shared-ci-images':
                self.assertEqual(
                    step['with']['ready-state'],
                    '${{ inputs.image_ready_state }}',
                )
        action = yaml.safe_load(
            (ROOT / '.github/actions/shared-ci-images/action.yml').read_text()
        )
        self.assertEqual(action['inputs']['ready-state']['default'], '')
        resolver = next(
            step
            for step in action['runs']['steps']
            if step.get('id') == 'resolve'
        )
        self.assertIn('command=resolve', resolver['run'])
        self.assertIn('command=import-ready', resolver['run'])
        self.assertIn('[[ -n "$SHARED_IMAGE_READY_STATE" ]]', resolver['run'])
        self.assertEqual(
            resolver['env']['SHARED_IMAGE_READY_STATE'],
            '${{ inputs.ready-state }}',
        )
        verification = action['runs']['steps'][-1]
        self.assertIn('shared_ci_images.py verify', verification['run'])
        self.assertNotIn('if', verification)
        self.assertNotIn('continue-on-error', verification)


if __name__ == '__main__':
    unittest.main()
