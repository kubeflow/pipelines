"""Validate shared CI source, attempt, and archive integrity."""

import copy
import io
import json
import tempfile
import unittest
import zipfile
from pathlib import Path
from unittest import mock

import shared_ci_images as shared


def identity(run_id=10):
    return {
        'version': 1,
        'repository': 'upstream/pipelines',
        'repository_id': 100,
        'event': 'pull_request',
        'ref': 'refs/pull/23/merge',
        'source_sha': 'a' * 40,
        'run_id': run_id,
        'run_attempt': 1,
        'pr': {
            'number': 23,
            'head_repository': 'fork/pipelines',
            'head_repository_id': 200,
            'head_sha': 'b' * 40,
            'base_repository': 'upstream/pipelines',
            'base_repository_id': 100,
            'base_ref': 'main',
            'base_sha': 'c' * 40,
        },
    }


def run_for(source):
    pr = source['pr']
    return {
        'id': source['run_id'],
        'run_attempt': source['run_attempt'],
        'event': source['event'],
        'path': shared.WORKFLOW,
        'head_sha': pr['head_sha'] if pr else source['source_sha'],
        'repository': {
            'id': source['repository_id'],
            'full_name': source['repository'],
        },
        'head_repository': {
            'id': pr['head_repository_id'] if pr else source['repository_id'],
            'full_name': pr['head_repository'] if pr else source['repository'],
        },
        'status': 'in_progress',
        'conclusion': None,
        'pull_requests': [],
    }


class FakeAPI:
    def __init__(self, source):
        self.source = source
        self.current_run = run_for(source)
        self.items = {}
        self.documents = {}
        self.run_error = None
        self.add('ci-image-source-attempt-1', source)

    def add(self, name, document=None):
        artifact_id = len(self.items) + 1
        pr = self.source['pr']
        self.items[artifact_id] = {
            'id': artifact_id,
            'name': name,
            'expired': False,
            'size_in_bytes': 100,
            'workflow_run': {
                'id': self.source['run_id'],
                'repository_id': self.source['repository_id'],
                'head_repository_id': pr['head_repository_id']
                if pr
                else self.source['repository_id'],
                'head_sha': pr['head_sha'] if pr else self.source['source_sha'],
            },
        }
        if document is not None:
            self.documents[artifact_id] = document
        return artifact_id

    def runs(self, sha):
        if self.run_error:
            raise self.run_error
        return [self.current_run]

    def run(self, run_id):
        return self.current_run

    def artifacts(self, run_id, *, require_complete=False):
        return list(self.items.values())

    def artifact(self, artifact_id):
        return self.items[artifact_id]

    def document(self, artifact, filename):
        return copy.deepcopy(self.documents[artifact['id']])

    def bundle(self, image, architecture, directory):
        artifact_id = self.add(shared.artifact_name(image, architecture, 1))
        for filename in shared.filenames(image, architecture):
            (directory / filename).write_bytes(filename.encode())
        document = shared.make_record(
            self.source, architecture, image, directory
        )
        provenance = shared.provenance_name(image, architecture)
        shared.write_json(directory / provenance, document)
        return dict(
            identity=self.source,
            architecture=architecture,
            image=image,
            artifact_id=artifact_id,
            artifact_name=self.items[artifact_id]['name'],
            provenance=provenance,
            files=document['files'],
        )

    def images(self, architecture, directory):
        return [
            self.bundle(image, architecture, directory)
            for image in shared.IMAGES
        ]

    def runtime(self, directory):
        self.bundle('runtime-base-images', 'amd64', directory)


class SharedImageTests(unittest.TestCase):
    def test_queue_identity_accepts_exact_supported_release(self):
        for branch in ['master', 'main', 'release-2.18', 'release-2.19']:
            for event in ['merge_group', 'workflow_dispatch']:
                with self.subTest(branch=branch, event=event):
                    value = identity()
                    ref = (
                        f'refs/heads/gh-readonly-queue/{branch}/pr-7-candidate'
                    )
                    value.update(
                        event=event,
                        ref=ref,
                        pr=None,
                        merge_group={
                            'head_sha': value['source_sha'],
                            'head_ref': ref,
                            'base_sha': 'd' * 40,
                            'base_ref': f'refs/heads/{branch}',
                        },
                    )
                    if branch == 'release-2.19':
                        with self.assertRaises(shared.InvalidEvidence):
                            shared.validate_identity(value)
                    else:
                        self.assertEqual(shared.validate_identity(value), value)
                        value['merge_group']['head_ref'] = ref.replace(
                            branch, 'release-2.19'
                        )
                        with self.assertRaises(shared.InvalidEvidence):
                            shared.validate_identity(value)

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.directory = Path(self.temp.name)
        self.producer = identity()
        self.consumer = identity(20)
        self.api = FakeAPI(self.producer)
        self.state_path = self.directory / 'state.json'

    def resolve(self, kind='images', architecture='amd64'):
        return shared.resolve(
            self.api,
            self.consumer,
            architecture,
            kind,
            self.state_path,
            timeout=1,
            poll=1,
        )

    def test_ready_at_eleven_seconds_resolves_by_twenty_without_publisher(self):
        now = [0]

        def sleep(seconds):
            now[0] += seconds
            if now[0] >= 11 and len(self.api.items) == 1:
                self.api.images('amd64', self.directory)

        state = shared.resolve(
            self.api,
            self.consumer,
            'amd64',
            'images',
            self.state_path,
            timeout=60,
            clock=lambda: now[0],
            sleep=sleep,
        )
        self.assertEqual(now[0], 20)
        self.assertEqual(len(self.api.items), len(shared.IMAGES) + 1)
        self.assertEqual(len(state['sets']['images']), len(shared.IMAGES))
        self.assertIsNone(state['sets']['images'][0]['files']['apiserver.tar'])
        shared.verify(self.api, state, self.consumer, self.directory, 'flat')
        self.assertEqual(
            state['sets']['images'][0]['files']['apiserver.tar'],
            shared.checksum(self.directory / 'apiserver.tar'),
        )

    def test_bundle_accepts_exact_images_and_rejects_extra_evidence(self):
        self.api.images('amd64', self.directory)
        shared.validate_bundle(self.producer, 'amd64', self.directory)
        for name in ('unrelated.txt', 'apiserver.go-provenance'):
            with self.subTest(name=name):
                extra = self.directory / name
                extra.write_text('unexpected')
                with self.assertRaisesRegex(
                    shared.InvalidEvidence, 'unexpected bundle'
                ):
                    shared.validate_bundle(
                        self.producer, 'amd64', self.directory
                    )
                extra.unlink()

    def test_bundled_provenance_tampering_fails_closed(self):
        for field, value in [
            ('version', 1),
            ('identity', identity(99)),
            ('architecture', 'arm64'),
            ('image', 'launcher'),
            ('files', {'../escape.tar': 'a' * 64}),
        ]:
            with self.subTest(field=field):
                self.api = FakeAPI(self.producer)
                self.state_path.unlink(missing_ok=True)
                self.api.images('amd64', self.directory)
                state = self.resolve()
                path = self.directory / 'apiserver.provenance.json'
                document = json.loads(path.read_text())
                document[field] = value
                shared.write_json(path, document)
                with self.assertRaises(shared.InvalidEvidence):
                    shared.verify(
                        self.api, state, self.consumer, self.directory, 'flat'
                    )

    @staticmethod
    def response(status=200, document=None, headers=None):
        lines = [f'HTTP/2.0 {status} Result']
        lines.extend(
            f'{key}: {value}' for key, value in (headers or {}).items()
        )
        payload = '\r\n'.join(lines) + '\r\n\r\n'
        if document is not None:
            payload += json.dumps(document)
        return mock.Mock(
            returncode=0 if status == 200 else 1,
            stdout=payload.encode(),
            stderr=b'',
        )

    def test_conditional_pagination_retains_304_pages_and_refreshes_changes(
        self,
    ):
        api = shared.GitHub('upstream/pipelines')
        api.polling = True
        suffix = 'actions/runs/10/artifacts?per_page=100'
        page2 = suffix + '&page=2'
        link = f'<https://api.github.com/{api.prefix}/{page2}>; rel="next"'
        responses = [
            self.response(
                document={'artifacts': [{'id': 1}]},
                headers={'ETag': '"one"', 'Link': link},
            ),
            self.response(
                document={'artifacts': [{'id': 2}]}, headers={'ETag': '"two"'}
            ),
            self.response(304),
            self.response(
                document={'artifacts': [{'id': 3}]}, headers={'ETag': '"three"'}
            ),
            self.response(
                document={'artifacts': [{'id': 4}]}, headers={'ETag': '"four"'}
            ),
        ]
        with mock.patch.object(
            shared.subprocess, 'run', side_effect=responses
        ) as request:
            self.assertEqual(api.artifacts(10), [{'id': 1}, {'id': 2}])
            self.assertEqual(api.artifacts(10), [{'id': 1}, {'id': 3}])
            self.assertEqual(api.artifacts(10), [{'id': 4}])
        self.assertIn('If-None-Match: "one"', request.call_args_list[2].args[0])
        self.assertIn('If-None-Match: "two"', request.call_args_list[3].args[0])
        self.assertEqual(request.call_count, 5)

    def test_run_revalidation_is_shared_by_steps_of_one_job(self):
        path = self.directory / 'state.json.revalidation.json'
        suffix = 'actions/runs/10'
        run = run_for(self.producer)
        with mock.patch.object(
            shared.subprocess,
            'run',
            side_effect=[
                self.response(document=run, headers={'ETag': 'W/"one"'}),
                self.response(304),
                self.response(
                    document=dict(run, run_attempt=2),
                    headers={'ETag': 'W/"two"'},
                ),
                self.response(304),
            ],
        ) as request:
            # Each step is a separate process with its own client.
            first = shared.GitHub('upstream/pipelines', path).run(10)
            second = shared.GitHub('upstream/pipelines', path).run(10)
            changed = shared.GitHub('upstream/pipelines', path).run(10)
            settled = shared.GitHub('upstream/pipelines', path).run(10)
        self.assertEqual(first, run)
        self.assertEqual(second, run)
        self.assertEqual(changed['run_attempt'], 2)
        self.assertEqual(settled, changed)
        commands = [call.args[0] for call in request.call_args_list]
        self.assertFalse(any('If-None-Match' in arg for arg in commands[0]))
        self.assertIn('If-None-Match: W/"one"', commands[1])
        self.assertIn('If-None-Match: W/"one"', commands[2])
        self.assertIn('If-None-Match: W/"two"', commands[3])
        self.assertTrue(
            all(f'repos/upstream/pipelines/{suffix}' in c for c in commands)
        )
        self.assertEqual(
            json.loads(path.read_text()),
            {suffix: shared.revalidation_entry('W/"two"', changed)},
        )

    def test_run_revalidation_misses_never_fail_or_reuse_a_response(self):
        path = self.directory / 'state.json.revalidation.json'
        suffix = 'actions/runs/10'
        run = run_for(self.producer)
        other = self.directory / 'other.json'
        stored = {suffix: shared.revalidation_entry('W/"link"', run)}
        other.write_text(json.dumps(stored))
        # Valid JSON whose response no longer matches its digest.
        altered = shared.revalidation_entry('W/"one"', run)
        altered[1] = dict(run, run_attempt=2)
        retagged = shared.revalidation_entry('W/"one"', run)
        retagged[0] = 'W/"two"'
        entries = [
            None,
            '{',
            '[]',
            json.dumps(
                {'actions/runs/11': shared.revalidation_entry('W/"other"', run)}
            ),
            json.dumps({suffix: shared.revalidation_entry('', run)}),
            json.dumps({suffix: shared.revalidation_entry('W/"one"', [run])}),
            json.dumps({suffix: ['W/"one"', run]}),
            json.dumps({suffix: ['W/"one"', run, 'not-a-digest']}),
            json.dumps({suffix: altered}),
            json.dumps({suffix: retagged}),
            other,
        ]
        for entry in entries:
            with self.subTest(entry=entry):
                path.unlink(missing_ok=True)
                if isinstance(entry, Path):
                    path.symlink_to(entry)
                elif entry is not None:
                    path.write_text(entry)
                with mock.patch.object(
                    shared.subprocess,
                    'run',
                    return_value=self.response(document=run),
                ) as request:
                    api = shared.GitHub('upstream/pipelines', path)
                    self.assertEqual(api.run(10), run)
                self.assertFalse(
                    any(
                        'If-None-Match' in arg
                        for arg in request.call_args.args[0]
                    )
                )
        # A response without a validator leaves nothing to revalidate.
        self.assertEqual(json.loads(other.read_text()), stored)
        path.unlink()
        with mock.patch.object(
            shared.subprocess, 'run', return_value=self.response(document=run)
        ):
            shared.GitHub('upstream/pipelines', path).run(10)
        self.assertFalse(path.exists())

    def test_run_reads_stay_unconditional_without_revalidation(self):
        run = run_for(self.producer)
        with mock.patch.object(
            shared.subprocess,
            'run',
            return_value=self.response(document=run, headers={'ETag': '"one"'}),
        ) as request:
            api = shared.GitHub('upstream/pipelines')
            self.assertEqual(api.run(10), run)
            self.assertEqual(api.run(10), run)
        self.assertEqual(request.call_count, 2)
        for call in request.call_args_list:
            self.assertFalse(
                any('If-None-Match' in arg for arg in call.args[0])
            )
        self.assertEqual(list(self.directory.iterdir()), [])

    def test_verify_cli_records_the_run_validator_beside_its_state(self):
        self.assertEqual(
            shared.revalidation_path(Path('/tmp/kfp-shared-images.json')),
            Path('/tmp/kfp-shared-images.json.revalidation.json'),
        )
        source = Path(shared.__file__).read_text()
        self.assertIn(
            'api.revalidation = revalidation_path(args.state)', source
        )

    def test_full_last_page_is_polled_again_until_its_successor_appears(self):
        api = shared.GitHub('upstream/pipelines')
        api.polling = True
        suffix = 'actions/runs/10/artifacts?per_page=100'
        page2 = suffix + '&page=2'
        link = f'<https://api.github.com/{api.prefix}/{page2}>; rel="next"'
        full = {
            'total_count': 100,
            'artifacts': [{'id': i} for i in range(100)],
        }
        # Artifact 101 leaves the first 100 unchanged. Even if GitHub kept the
        # first page's ETag, a full last page is never asked for a 304.
        responses = [
            self.response(document=full, headers={'ETag': '"full"'}),
            self.response(document=full, headers={'ETag': '"full"'}),
            self.response(
                document=dict(full, total_count=101),
                headers={'ETag': '"full"', 'Link': link},
            ),
            self.response(
                document={'total_count': 101, 'artifacts': [{'id': 100}]},
                headers={'ETag': '"last"'},
            ),
            self.response(304),
            self.response(304),
        ]
        with mock.patch.object(
            shared.subprocess, 'run', side_effect=responses
        ) as request:
            self.assertEqual(len(api.artifacts(10)), 100)
            self.assertEqual(len(api.artifacts(10)), 100)
            self.assertEqual(len(api.artifacts(10)), 101)
            # With a next link and a short last page, both are revalidated.
            self.assertEqual(len(api.artifacts(10)), 101)
        commands = [call.args[0] for call in request.call_args_list]
        for command in commands[:4]:
            self.assertFalse(any('If-None-Match' in arg for arg in command))
        self.assertIn('If-None-Match: "full"', commands[4])
        self.assertIn('If-None-Match: "last"', commands[5])
        self.assertEqual(request.call_count, 6)

    def test_pages_that_could_hide_a_successor(self):
        counted = {'total_count': 2, 'artifacts': [{'id': 1}, {'id': 2}]}
        run = run_for(self.producer)
        for suffix, document, next_page, expected in (
            ('artifacts?per_page=2', counted, None, True),
            ('artifacts?per_page=3', counted, None, False),
            ('artifacts?per_page=2', counted, 'artifacts?page=2', False),
            ('artifacts?page=1&per_page=2', counted, None, True),
            ('artifacts', counted, None, True),
            ('refs?per_page=100', [{'ref': 'a'}], None, True),
            ('refs?per_page=100', [{'ref': 'a'}], 'refs?page=2', False),
            ('actions/runs/10', run, None, False),
        ):
            with self.subTest(suffix=suffix, next_page=next_page):
                self.assertIs(
                    shared.may_hide_next_page(suffix, document, next_page),
                    expected,
                )

    def test_uncached_304_and_unsafe_pagination_fail_closed(self):
        api = shared.GitHub('upstream/pipelines')
        for response in [
            self.response(304),
            self.response(
                document={},
                headers={'Link': '<https://evil.example/api>; rel="next"'},
            ),
        ]:
            with mock.patch.object(
                shared.subprocess, 'run', return_value=response
            ):
                with self.assertRaises(shared.InvalidEvidence):
                    api.conditional_page('actions/runs/10')

    def test_conditional_requests_honor_rate_headers_and_deadline(self):
        api = shared.GitHub('upstream/pipelines')
        api.deadline = 45
        for headers, expected in [
            ({'Retry-After': '17'}, 17),
            ({'X-RateLimit-Remaining': '0', 'X-RateLimit-Reset': '125'}, 25),
        ]:
            with (
                mock.patch.object(shared.time, 'monotonic', return_value=40),
                mock.patch.object(shared.time, 'time', return_value=100),
                mock.patch.object(
                    shared.subprocess,
                    'run',
                    return_value=self.response(429, headers=headers),
                ) as request,
            ):
                with self.assertRaises(shared.APIError) as raised:
                    api.conditional_page('actions/runs/10')
                self.assertEqual(raised.exception.retry_after, expected)
                self.assertEqual(request.call_args.kwargs['timeout'], 5)

    def test_unconditional_requests_preserve_rate_limits_without_cache(self):
        for mode in ({}, {'binary': True}, {'pages': True}):
            for headers, expected in [
                ({'Retry-After': '120'}, 120),
                (
                    {'X-RateLimit-Remaining': '0', 'X-RateLimit-Reset': '225'},
                    125,
                ),
            ]:
                with self.subTest(mode=mode, headers=headers):
                    api = shared.GitHub('upstream/pipelines')
                    api.pages['actions/runs/10'] = ('"cached"', {}, None)
                    with (
                        mock.patch.object(
                            shared.time, 'time', return_value=100
                        ),
                        mock.patch.object(
                            shared.subprocess,
                            'run',
                            return_value=self.response(429, headers=headers),
                        ) as request,
                    ):
                        with self.assertRaises(shared.APIError) as raised:
                            api.request('actions/runs/10', **mode)
                    self.assertEqual(raised.exception.retry_after, expected)
                    self.assertNotIn(
                        'If-None-Match: "cached"', request.call_args.args[0]
                    )

    def test_unconditional_binary_response_keeps_exact_bytes(self):
        api = shared.GitHub('upstream/pipelines')
        payload = b'PK\x03\x04\r\n\r\n\x00\xff'
        response = self.response()
        response.stdout += payload
        with mock.patch.object(shared.subprocess, 'run', return_value=response):
            self.assertEqual(
                api.request('actions/artifacts/1/zip', binary=True), payload
            )
        self.assertEqual(api.pages, {})

    def test_unconditional_binary_304_fails_closed(self):
        api = shared.GitHub('owner/repo')
        with mock.patch.object(
            shared.subprocess, 'run', return_value=self.response(304)
        ):
            with self.assertRaises(shared.InvalidEvidence):
                api.request('actions/artifacts/1/zip', binary=True)

    def test_unconditional_pagination_remains_fresh(self):
        api = shared.GitHub('upstream/pipelines')
        suffix = 'actions/runs/10/artifacts?per_page=100'
        second = suffix + '&page=2'
        responses = [
            self.response(
                document={'artifacts': [{'id': 1}]},
                headers={
                    'ETag': '"one"',
                    'Link': f'<https://api.github.com/{api.prefix}/{second}>; rel="next"',
                },
            ),
            self.response(document={'artifacts': [{'id': 2}]}),
        ]
        with mock.patch.object(shared.subprocess, 'run', side_effect=responses):
            self.assertEqual(api.artifacts(10), [{'id': 1}, {'id': 2}])
        self.assertEqual(api.pages, {})

    def test_transport_errors_retry_but_malformed_success_fails_closed(self):
        api = shared.GitHub('upstream/pipelines')
        for stdout in (b'', b'HTTP/'):
            with mock.patch.object(
                shared.subprocess,
                'run',
                return_value=mock.Mock(
                    returncode=1, stdout=stdout, stderr=b'sensitive diagnostic'
                ),
            ):
                with self.assertRaisesRegex(
                    shared.APIError, 'transport unavailable'
                ):
                    api.conditional_page('actions/runs/10')
        with mock.patch.object(
            shared.subprocess,
            'run',
            return_value=mock.Mock(
                returncode=0, stdout=b'bad response', stderr=b''
            ),
        ):
            with self.assertRaises(shared.InvalidEvidence):
                api.conditional_page('actions/runs/10')

    def test_nonfinite_rate_delays_use_bounded_default(self):
        api = shared.GitHub('upstream/pipelines')
        for value in ('nan', 'inf', '-inf'):
            with mock.patch.object(
                shared.subprocess,
                'run',
                return_value=self.response(429, headers={'Retry-After': value}),
            ):
                with self.assertRaises(shared.APIError) as raised:
                    api.conditional_page('actions/runs/10')
                self.assertEqual(raised.exception.retry_after, 60)

    def test_run_status_is_revalidated_every_thirty_seconds(self):
        api = shared.GitHub('upstream/pipelines')
        api.polling = True
        with (
            mock.patch.object(
                shared.time, 'monotonic', side_effect=[0, 10, 30, 30]
            ),
            mock.patch.object(
                api,
                'conditional_page',
                return_value=(self.api.current_run, None),
            ) as request,
        ):
            api.run(10)
            api.run(10)
            api.run(10)
        self.assertEqual(request.call_count, 2)

    def test_actual_merge_sha_not_head_sha_controls_reuse(self):
        self.api.images('amd64', self.directory)
        self.consumer['source_sha'] = 'd' * 40
        self.api.current_run.update(status='completed', conclusion='success')
        now = [0]

        def wait(seconds):
            self.assertFalse(self.state_path.exists())
            now[0] += seconds

        with (
            mock.patch.object(
                self.api, 'document', wraps=self.api.document
            ) as read,
            self.assertRaisesRegex(
                shared.InvalidEvidence, 'Timed out.*producer'
            ),
        ):
            shared.resolve(
                self.api,
                self.consumer,
                'amd64',
                'images',
                self.state_path,
                timeout=90,
                poll=30,
                clock=lambda: now[0],
                sleep=wait,
            )
        self.assertEqual(now[0], 90)
        self.assertFalse(self.state_path.exists())
        self.assertEqual(read.call_count, 1)

    def test_waits_for_newly_visible_producer_with_matching_merge_sha(self):
        self.consumer['source_sha'] = 'd' * 40
        self.api.images('amd64', self.directory)
        self.api.current_run.update(status='completed', conclusion='success')
        stale_source = self.api.items.pop(1)
        matching = self.newer_candidate(dict(self.consumer, run_id=30))
        matching.items.clear()
        self.api.run = matching.run
        now = [0]
        self.api.runs = lambda sha: (
            [self.api.current_run]
            if now[0] < 90
            else [matching.current_run, self.api.current_run]
        )

        def wait(seconds):
            self.assertFalse(self.state_path.exists())
            now[0] += seconds
            if now[0] == 30:
                # Its late source identifies the completed run as unrelated.
                # Its publication grace must not shorten discovery.
                self.api.items[1] = stale_source
            elif now[0] == 120:
                matching.add('ci-image-source-attempt-1', matching.source)
                matching.images('amd64', self.directory)

        state = shared.resolve(
            self.api,
            self.consumer,
            'amd64',
            'images',
            self.state_path,
            timeout=150,
            poll=30,
            clock=lambda: now[0],
            sleep=wait,
        )
        self.assertEqual(now[0], 120)
        self.assertEqual(state['identity'], matching.source)
        self.assertEqual(json.loads(self.state_path.read_text()), state)

    def test_new_candidate_uses_discovery_deadline_for_first_request(self):
        self.api.current_run.update(status='completed', conclusion='success')
        self.api.items.clear()
        matching = self.newer_candidate(dict(self.consumer, run_id=30))
        matching.images('amd64', self.directory)
        now = [0]
        self.api.runs = lambda sha: (
            [self.api.current_run] if now[0] < 50 else [matching.current_run]
        )
        self.api.run = matching.run
        artifacts = self.api.artifacts

        def slow_artifacts(run_id):
            if run_id == matching.current_run['id'] and now[0] == 50:
                # A transient error after the old cutoff must also retry
                # under the discovery budget.
                self.assertEqual(self.api.deadline, 150)
                now[0] += 11
                raise shared.APIError('temporary artifact service error')
            return artifacts(run_id)

        def wait(seconds):
            now[0] += seconds

        self.api.artifacts = slow_artifacts
        state = shared.resolve(
            self.api,
            self.consumer,
            'amd64',
            'images',
            self.state_path,
            timeout=150,
            poll=50,
            clock=lambda: now[0],
            sleep=wait,
        )
        self.assertEqual(now[0], 111)
        self.assertEqual(state['identity'], matching.source)

    def newer_candidate(self, source):
        newer = FakeAPI(source)
        original_artifacts = self.api.artifacts
        original_document = self.api.document
        self.api.runs = lambda sha: [newer.current_run, self.api.current_run]
        self.api.artifacts = lambda run_id: (
            newer.artifacts(run_id)
            if run_id == source['run_id']
            else original_artifacts(run_id)
        )
        self.api.document = lambda artifact, filename: (
            newer.document(artifact, filename)
            if artifact['workflow_run']['id'] == source['run_id']
            else original_document(artifact, filename)
        )
        return newer

    def test_other_pr_same_head_does_not_hide_matching_producer(self):
        self.api.images('amd64', self.directory)
        for failed in (False, True):
            with self.subTest(failed=failed):
                source = identity(30)
                source['pr']['number'] = 24
                source['ref'] = 'refs/pull/24/merge'
                source['source_sha'] = 'd' * 40
                newer = self.newer_candidate(source)
                if failed:
                    newer.current_run.update(
                        status='completed', conclusion='failure'
                    )
                state = shared.resolve_once(
                    self.api, self.consumer, 'amd64', 'images', None
                )
                self.assertEqual(state['identity'], self.producer)

    def test_newest_same_source_cannot_fall_back_to_older_success(self):
        self.api.images('amd64', self.directory)
        for problem in ('failed', 'missing', 'malformed'):
            with self.subTest(problem=problem):
                newer = self.newer_candidate(identity(30))
                if problem == 'failed':
                    newer.current_run.update(
                        status='completed', conclusion='failure'
                    )
                elif problem == 'missing':
                    newer.items.clear()
                else:
                    newer.documents[1] = {'version': 1}
                with self.assertRaises(
                    (shared.InvalidEvidence, shared.NotReady)
                ):
                    shared.resolve_once(
                        self.api, self.consumer, 'amd64', 'images', None
                    )

    def test_identity_rejects_other_base_and_fork(self):
        for key, value in [
            ('base_sha', 'd' * 40),
            ('base_ref', 'release-3'),
            ('head_repository', 'other/pipelines'),
            ('number', 99),
        ]:
            with self.subTest(key=key):
                changed = copy.deepcopy(self.producer)
                changed['pr'][key] = value
                with self.assertRaises(shared.InvalidEvidence):
                    shared.same_source(changed, self.consumer)

    def test_empty_api_pr_array_is_supported(self):
        shared.validate_run(self.api.current_run, self.producer)

    def test_wrong_repo_head_repo_event_workflow_or_attempt_rejected(self):
        for path, value in [
            ('path', 'other.yml'),
            ('event', 'push'),
            ('run_attempt', 2),
            ('head_sha', 'e' * 40),
            ('repository', {'id': 999}),
            ('head_repository', {'id': 999}),
        ]:
            with self.subTest(path=path):
                run = dict(self.api.current_run, **{path: value})
                with self.assertRaises(shared.InvalidEvidence):
                    shared.validate_run(run, self.producer)

    def test_runtime_then_images_pin_one_attempt_and_nested_layout(self):
        self.api.runtime(self.directory)
        runtime = self.resolve('runtime')
        shared.verify(self.api, runtime, self.consumer, self.directory, 'flat')
        self.api.images('amd64', self.directory)
        state = self.resolve()
        self.assertEqual(set(state['sets']), {'runtime', 'images'})
        shared.verify(self.api, state, self.consumer, self.directory, 'nested')
        self.assertTrue((self.directory / 'frontend/frontend.tar').is_file())
        self.assertFalse((self.directory / 'frontend.tar').exists())

    def test_optional_tensorboard_set_uses_same_producer_and_checksums(self):
        for architecture in ('amd64', 'arm64'):
            with self.subTest(architecture=architecture):
                self.state_path.unlink(missing_ok=True)
                self.api = FakeAPI(self.producer)
                self.api.images(architecture, self.directory)
                # Ordinary branch images must resolve before TensorBoard exists.
                ordinary = self.resolve(architecture=architecture)
                self.assertNotIn(
                    'tensorboard',
                    [r['image'] for r in ordinary['sets']['images']],
                )
                self.api.bundle('tensorboard', architecture, self.directory)
                state = self.resolve('tensorboard', architecture)
                self.assertEqual(state['identity'], ordinary['identity'])
                self.assertEqual(
                    [r['image'] for r in state['sets']['tensorboard']],
                    ['tensorboard'],
                )
                shared.verify(
                    self.api,
                    state,
                    self.consumer,
                    self.directory,
                    'flat',
                    'tensorboard',
                )
                name = shared.filenames('tensorboard', architecture)[0]
                (self.directory / name).write_bytes(b'tampered')
                with self.assertRaisesRegex(
                    shared.InvalidEvidence, 'Checksum mismatch'
                ):
                    shared.verify(
                        self.api,
                        state,
                        self.consumer,
                        self.directory,
                        'flat',
                        'tensorboard',
                    )

    def test_arm_checksums_include_existing_identity_record(self):
        self.api.images('arm64', self.directory)
        state = self.resolve(architecture='arm64')
        shared.verify(self.api, state, self.consumer, self.directory, 'flat')
        self.assertTrue((self.directory / 'frontend-arm64.json').is_file())
        (self.directory / 'frontend-arm64.json').write_text('wrong')
        with self.assertRaisesRegex(
            shared.InvalidEvidence, 'Checksum mismatch'
        ):
            shared.verify(
                self.api, state, self.consumer, self.directory, 'flat'
            )

    def test_rerun_between_phases_fails_instead_of_switching(self):
        self.api.runtime(self.directory)
        self.resolve('runtime')
        self.api.current_run['run_attempt'] = 2
        with self.assertRaisesRegex(
            shared.InvalidEvidence, 'run_attempt mismatch'
        ):
            self.resolve()

    def test_rerun_during_download_is_rejected(self):
        self.api.images('amd64', self.directory)
        state = self.resolve()
        self.api.current_run['run_attempt'] = 2
        with self.assertRaisesRegex(
            shared.InvalidEvidence, 'run_attempt mismatch'
        ):
            shared.verify(
                self.api, state, self.consumer, self.directory, 'flat'
            )

    def test_failed_queue_producer_warns_against_stale_reruns(self):
        branch = 'gh-readonly-queue/main/pr-7-candidate'
        source = identity()
        source.update(
            event='workflow_dispatch',
            ref=f'refs/heads/{branch}',
            pr=None,
            merge_group={
                'head_sha': source['source_sha'],
                'head_ref': f'refs/heads/{branch}',
                'base_sha': 'd' * 40,
                'base_ref': 'refs/heads/main',
            },
        )
        run = run_for(source)
        run.update(head_branch=branch, status='completed', conclusion='failure')
        with self.assertRaisesRegex(shared.InvalidEvidence, 'do not rerun'):
            shared.validate_run(run, source)

    def test_terminal_failed_producer_rejects_available_artifacts(self):
        self.api.images('amd64', self.directory)
        self.api.current_run.update(status='completed', conclusion='failure')
        with self.assertRaisesRegex(
            shared.InvalidEvidence, 'rerun the complete producer'
        ):
            self.resolve()

    def test_expired_image_artifact_is_rejected(self):
        records = self.api.images('amd64', self.directory)
        self.api.items[records[0]['artifact_id']]['expired'] = True
        with self.assertRaisesRegex(shared.InvalidEvidence, 'expired'):
            self.resolve()

    def test_mixed_attempt_record_rejected(self):
        records = self.api.images('amd64', self.directory)
        records[0] = copy.deepcopy(records[0])
        records[0]['identity']['run_attempt'] = 2
        with self.assertRaisesRegex(shared.InvalidEvidence, 'Mixed source'):
            shared.make_manifest(self.producer, 'amd64', records, self.api)

    def test_all_distinct_images_are_required(self):
        records = self.api.images('amd64', self.directory)
        for invalid in (records[:-1], records[:-1] + [records[0]]):
            with self.assertRaises(shared.InvalidEvidence):
                shared.make_manifest(self.producer, 'amd64', invalid, self.api)

    def test_path_traversal_record_is_rejected(self):
        records = self.api.images('amd64', self.directory)
        records[0]['files'] = {'../escape.tar': 'a' * 64}
        with self.assertRaisesRegex(shared.InvalidEvidence, 'inventory'):
            shared.make_manifest(self.producer, 'amd64', records, self.api)

    def test_corruption_and_symlink_rejected_before_rearrangement(self):
        self.api.images('amd64', self.directory)
        state = self.resolve()
        (self.directory / 'frontend.tar').write_text('corrupt')
        with self.assertRaisesRegex(
            shared.InvalidEvidence, 'Checksum mismatch'
        ):
            shared.verify(
                self.api, state, self.consumer, self.directory, 'nested'
            )
        self.assertFalse((self.directory / 'apiserver').exists())
        (self.directory / 'frontend.tar').unlink()
        (self.directory / 'frontend.tar').symlink_to(
            self.directory / 'launcher.tar'
        )
        with self.assertRaisesRegex(shared.InvalidEvidence, 'unsafe'):
            shared.verify(
                self.api, state, self.consumer, self.directory, 'flat'
            )

    def test_manual_consumers_allow_push_but_never_pr(self):
        manual = dict(
            self.consumer,
            event='workflow_dispatch',
            ref='refs/heads/main',
            pr=None,
        )
        push = dict(manual, event='push', run_id=10)
        shared.same_source(push, manual)
        with self.assertRaises(shared.InvalidEvidence):
            shared.same_source(self.producer, manual)
        with self.assertRaises(shared.InvalidEvidence):
            shared.same_source(dict(push, ref='refs/heads/release-3'), manual)

    def test_output_uses_immutable_ids_and_flat_required_files(self):
        records = self.api.images('amd64', self.directory)
        state = self.resolve()
        output = self.directory / 'outputs'
        shared.emit_outputs(output, state, 'images')
        text = output.read_text()
        self.assertIn('run-id=10\n', text)
        self.assertIn(
            'artifact-ids=' + ','.join(str(r['artifact_id']) for r in records),
            text,
        )
        self.assertIn('\nfrontend.tar\n', text)

    def test_bounded_wait_retries_api_errors_and_missing_artifacts(self):
        now = [0]

        def sleep(seconds):
            now[0] += seconds

        for error in (None, shared.APIError('unavailable')):
            self.api.run_error = error
            now[0] = 0
            with self.assertRaisesRegex(shared.InvalidEvidence, 'Timed out'):
                shared.resolve(
                    self.api,
                    self.consumer,
                    'amd64',
                    'images',
                    self.state_path,
                    timeout=2,
                    poll=1,
                    clock=lambda: now[0],
                    sleep=sleep,
                )
            self.assertEqual(now[0], 2)

    def test_delayed_publication_eventually_resolves(self):
        now = [0]

        def sleep(seconds):
            now[0] += seconds
            self.api.images('amd64', self.directory)

        state = shared.resolve(
            self.api,
            self.consumer,
            'amd64',
            'images',
            self.state_path,
            timeout=2,
            poll=1,
            clock=lambda: now[0],
            sleep=sleep,
        )
        self.assertEqual(state['identity']['run_id'], 10)

    def test_malformed_matching_run_cannot_hide_behind_older_success(self):
        malformed = dict(self.api.current_run, id='10')
        with self.assertRaisesRegex(
            shared.InvalidEvidence, 'Malformed matching'
        ):
            shared.candidate_runs(
                [malformed, self.api.current_run], self.consumer
            )

    def test_artifact_from_wrong_run_or_repository_rejected(self):
        artifact = copy.deepcopy(self.api.items[1])
        for field in ('id', 'repository_id', 'head_repository_id'):
            modified = copy.deepcopy(artifact)
            modified['workflow_run'][field] = 999
            with self.assertRaises(shared.InvalidEvidence):
                shared.validate_artifact(
                    modified, self.producer, artifact['name']
                )

    def test_download_rejects_extra_archive_entries(self):
        stream = io.BytesIO()
        with zipfile.ZipFile(stream, 'w') as archive:
            archive.writestr('source.json', json.dumps(self.producer))
            archive.writestr('../other', 'bad')
        api = shared.GitHub('upstream/pipelines')
        with mock.patch.object(api, 'request', return_value=stream.getvalue()):
            with self.assertRaises(shared.InvalidEvidence):
                api.document({'id': 1}, 'source.json')

    def test_sha_regression_guard_rejects_head_only_implementation(self):
        changed = dict(self.producer, source_sha='d' * 40)
        with self.assertRaises(shared.InvalidEvidence):
            shared.same_source(changed, self.consumer)

    def test_consumer_validation_uses_bulk_snapshots_not_per_image_requests(
        self,
    ):
        self.api.images('amd64', self.directory)
        with mock.patch.object(
            self.api,
            'artifact',
            side_effect=AssertionError('N+1 artifact request'),
        ):
            with mock.patch.object(
                self.api, 'artifacts', wraps=self.api.artifacts
            ) as listing:
                state = self.resolve()
                self.assertEqual(listing.call_count, 1)
            with mock.patch.object(
                self.api, 'artifacts', wraps=self.api.artifacts
            ) as listing:
                shared.verify(
                    self.api, state, self.consumer, self.directory, 'flat'
                )
                self.assertEqual(listing.call_count, 1)

    def test_completed_missing_manifest_has_short_publication_grace(self):
        self.api.current_run.update(status='completed', conclusion='success')
        now = [0]

        def sleep(seconds):
            now[0] += seconds

        with self.assertRaisesRegex(
            shared.InvalidEvidence, 'rerun the complete producer'
        ):
            shared.resolve(
                self.api,
                self.consumer,
                'amd64',
                'images',
                self.state_path,
                timeout=2400,
                poll=30,
                clock=lambda: now[0],
                sleep=sleep,
            )
        self.assertLessEqual(now[0], 60)

    def test_first_pr_workflow_not_registered_retries_404(self):
        api = shared.GitHub('upstream/pipelines')
        response = mock.Mock(returncode=1, stdout=b'', stderr=b'HTTP 404')
        with mock.patch.object(shared.subprocess, 'run', return_value=response):
            with self.assertRaises(shared.APIError):
                api.runs(self.consumer['pr']['head_sha'])

    def test_failed_only_rerun_with_old_source_expires_publication_grace(self):
        self.api.current_run.update(
            run_attempt=2, status='completed', conclusion='success'
        )
        now = [0]

        def sleep(seconds):
            now[0] += seconds

        with self.assertRaisesRegex(
            shared.InvalidEvidence, 'rerun the complete producer'
        ):
            shared.resolve(
                self.api,
                self.consumer,
                'amd64',
                'images',
                self.state_path,
                timeout=2400,
                poll=30,
                clock=lambda: now[0],
                sleep=sleep,
            )
        self.assertEqual(now[0], 60)

    def test_expiry_during_checksum_is_detected_by_fresh_snapshot(self):
        records = self.api.images('amd64', self.directory)
        state = self.resolve()
        original = shared.checksum

        def checksum_and_expire(path):
            result = original(path)
            if path.name == 'launcher.tar':
                self.api.items[records[0]['artifact_id']]['expired'] = True
            return result

        with mock.patch.object(
            shared, 'checksum', side_effect=checksum_and_expire
        ):
            with self.assertRaisesRegex(shared.InvalidEvidence, 'expired'):
                shared.verify(
                    self.api, state, self.consumer, self.directory, 'flat'
                )

    def test_api_request_timeout_respects_remaining_wait_budget(self):
        api = shared.GitHub('upstream/pipelines')
        api.deadline = 15
        response = self.response(document={})
        with mock.patch.object(shared.time, 'monotonic', return_value=10):
            with mock.patch.object(
                shared.subprocess, 'run', return_value=response
            ) as request:
                api.run(10)
                self.assertEqual(request.call_args.kwargs['timeout'], 5)
        with mock.patch.object(shared.time, 'monotonic', return_value=16):
            with self.assertRaisesRegex(shared.APIError, 'deadline'):
                api.run(10)

    def test_source_is_pinned_before_wait_and_polling_is_bounded(self):
        now = [0]
        sleeps = []

        def sleep(seconds):
            sleeps.append(seconds)
            now[0] += seconds
            state = json.loads(self.state_path.read_text())
            self.assertEqual(state['identity'], self.producer)
            self.assertEqual(state['sets'], {})

        with mock.patch.object(self.api, 'runs', wraps=self.api.runs) as runs:
            with mock.patch.object(
                self.api, 'document', wraps=self.api.document
            ) as document:
                with self.assertRaisesRegex(
                    shared.InvalidEvidence, 'Timed out'
                ):
                    shared.resolve(
                        self.api,
                        self.consumer,
                        'amd64',
                        'images',
                        self.state_path,
                        timeout=400,
                        clock=lambda: now[0],
                        sleep=sleep,
                    )
                self.assertEqual(runs.call_count, 1)
                self.assertEqual(document.call_count, 1)
        self.assertEqual(
            sleeps, [10] * 6 + [20, 40] + [60] * 3 + [40] + [10] * 6
        )

    def assert_late_publication_is_verified(
        self, timeout, poll, publish_at, expected
    ):
        now = [0]
        run = self.api.run

        def read_run(run_id):
            # The real GitHub client refuses to start a request at the deadline.
            if now[0] >= self.api.deadline:
                raise shared.APIError('GitHub API wait deadline reached')
            return run(run_id)

        def sleep(seconds):
            now[0] += seconds
            if now[0] >= publish_at and len(self.api.items) == 1:
                self.api.images('amd64', self.directory)

        with mock.patch.object(self.api, 'run', side_effect=read_run):
            state = shared.resolve(
                self.api,
                self.consumer,
                'amd64',
                'images',
                self.state_path,
                timeout=timeout,
                poll=poll,
                clock=lambda: now[0],
                sleep=sleep,
            )
        self.assertEqual(now[0], expected)
        self.assertEqual(state['identity'], self.producer)

    def test_build_publishing_in_final_minute_is_verified_before_deadline(self):
        self.assert_late_publication_is_verified(2400, 10, 2350, 2350)

    def test_last_usable_poll_with_unaligned_deadline(self):
        self.assert_late_publication_is_verified(405, 10, 399, 400)

    def test_last_usable_poll_with_interval_not_dividing_backoff_cap(self):
        self.assert_late_publication_is_verified(403, 7, 399, 399)

    def test_completed_producer_rechecks_publication_without_build_backoff(
        self,
    ):
        now = [0]
        sleeps = []

        def sleep(seconds):
            sleeps.append(seconds)
            now[0] += seconds
            if now[0] >= 120:
                self.api.current_run.update(
                    status='completed', conclusion='success'
                )
            if now[0] >= 130:
                self.api.images('amd64', self.directory)

        state = shared.resolve(
            self.api,
            self.consumer,
            'amd64',
            'images',
            self.state_path,
            clock=lambda: now[0],
            sleep=sleep,
        )
        self.assertEqual(sleeps, [10] * 6 + [20, 40, 10])
        self.assertEqual(state['identity'], self.producer)

    def test_attempt_change_during_initial_wait_rejects_reselection(self):
        now = [0]

        def sleep(seconds):
            now[0] += seconds
            self.api.current_run['run_attempt'] = 2

        with self.assertRaisesRegex(
            shared.InvalidEvidence, 'run_attempt mismatch'
        ):
            shared.resolve(
                self.api,
                self.consumer,
                'amd64',
                'images',
                self.state_path,
                timeout=120,
                poll=30,
                clock=lambda: now[0],
                sleep=sleep,
            )


if __name__ == '__main__':
    unittest.main()
