#!/usr/bin/env python3
"""Publish and resolve immutable CI image sets using read-only GitHub APIs."""

from __future__ import annotations

import argparse
import contextlib
import hashlib
import io
import json
import math
import os
import re
import subprocess
import sys
import time
import zipfile
from datetime import datetime
from pathlib import Path

WORKFLOW = '.github/workflows/ci-images.yml'
IMAGES = (
    'apiserver',
    'scheduledworkflow',
    'persistenceagent',
    'frontend',
    'viewer-crd-controller',
    'profile-controller',
    'driver',
    'launcher',
)
IMAGE_SETS = {
    'images': IMAGES,
    'runtime': ('runtime-base-images',),
    'tensorboard': ('tensorboard',),
}
ARCHITECTURES = ('amd64', 'arm64')


class InvalidEvidence(ValueError):
    pass


class UnavailableArtifact(InvalidEvidence):
    def __init__(self, message, name, artifact_id=None):
        super().__init__(message)
        self.name = name
        self.artifact_id = artifact_id


class NotReady(Exception):
    completed_producer = None
    artifact_name = None


class APIError(Exception):
    def __init__(self, message, retry_after=0):
        super().__init__(message)
        self.retry_after = retry_after


class RequestAccounting:
    """Measure gh invocations, not opaque redirects/retries inside gh."""

    def __init__(self):
        self.counts = {}
        self.rates = {}

    @contextlib.contextmanager
    def observe(self, suffix):
        observation = {'status': 'transport_error', 'headers': {}}
        try:
            yield observation
        finally:
            # Accounting cannot alter the result or original exception.
            try:
                path = suffix.split('?')[0]
                category = 'other'
                if re.fullmatch(
                    r'actions/(runs/[^/]+/artifacts|artifacts(?:/.*)?)', path
                ):
                    category = 'artifacts'
                elif re.fullmatch(
                    r'actions/(runs(?:/[^/]+)?|workflows/[^/]+/runs)', path
                ):
                    category = 'workflow_runs'
                key = (category, str(observation['status']))
                self.counts[key] = self.counts.get(key, 0) + 1
                headers = observation['headers']
                values = {}
                for field in ('limit', 'remaining', 'used', 'reset'):
                    value = headers.get('x-ratelimit-' + field, '')
                    if re.fullmatch(r'[0-9]{1,15}', value):
                        values[field] = int(value)
                if values:
                    resource = headers.get('x-ratelimit-resource')
                    if resource not in (
                        'core',
                        'graphql',
                        'search',
                        'code_search',
                        'integration_manifest',
                        'scim',
                        'actions_runner_registration',
                        'source_import',
                    ):
                        resource = 'other'
                    previous = self.rates.get(resource, {})
                    self.rates[resource] = {
                        'observations': previous.get('observations', 0) + 1,
                        'first': previous.get('first', values),
                        'last': values,
                    }
            except Exception:
                pass

    def emit(self, command):
        try:
            print(
                json.dumps(
                    {
                        'event': 'github_request_accounting',
                        'version': 1,
                        'scope': command
                        if command
                        in (
                            'source',
                            'record',
                            'prepare',
                            'import-ready',
                            'resolve',
                            'verify',
                        )
                        else 'other',
                        'measurement': 'gh_api_invocations',
                        'coverage': 'Each gh api invocation once; opaque redirects/retries inside gh and other Actions clients are excluded.',
                        'requests': sum(self.counts.values()),
                        'counts': [
                            {
                                'method': 'GET',
                                'category': category,
                                'status': status,
                                'count': count,
                            }
                            for (category, status), count in sorted(
                                self.counts.items()
                            )
                        ],
                        'rate_limits': self.rates,
                    },
                    sort_keys=True,
                ),
                file=sys.stderr,
            )
        except Exception:
            pass


def require(condition, message):
    if not condition:
        raise InvalidEvidence(message)


def positive(value):
    return type(value) is int and value > 0


def matches(pattern, value):
    return isinstance(value, str) and re.fullmatch(pattern, value) is not None


def queue_identity(value):
    return isinstance(value, dict) and (
        value.get('event') == 'merge_group'
        or str(value.get('ref', '')).startswith('refs/heads/gh-readonly-queue/')
    )


def source_events(identity):
    if queue_identity(identity):
        return ('merge_group', 'workflow_dispatch')
    if identity['event'] == 'workflow_dispatch':
        return ('push', 'workflow_dispatch')
    return (identity['event'],)


def validate_identity(value):
    fields = {
        'version',
        'repository',
        'repository_id',
        'event',
        'ref',
        'source_sha',
        'run_id',
        'run_attempt',
        'pr',
    }
    if queue_identity(value):
        fields.add('merge_group')
    require(
        isinstance(value, dict) and set(value) == fields, 'Malformed identity'
    )
    require(value['version'] == 1, 'Unsupported identity version')
    require(
        matches(r'[\w.-]+/[\w.-]+', value['repository']), 'Invalid repository'
    )
    for key in ('repository_id', 'run_id', 'run_attempt'):
        require(positive(value[key]), f'Invalid {key}')
    require(
        matches('[0-9a-f]{40}', value['source_sha']), 'Invalid checkout SHA'
    )
    require(
        value['event']
        in ('pull_request', 'push', 'workflow_dispatch', 'merge_group'),
        'Unsupported event',
    )
    require(matches('refs/.+', value['ref']), 'Invalid ref')
    pr = value['pr']
    if queue_identity(value):
        require(
            value['event'] in ('merge_group', 'workflow_dispatch'),
            'Unsupported queue event',
        )
        group = value['merge_group']
        require(
            isinstance(group, dict)
            and set(group) == {'head_sha', 'head_ref', 'base_sha', 'base_ref'},
            'Malformed merge group identity',
        )
        require(
            group['base_ref']
            in (
                'refs/heads/master',
                'refs/heads/main',
                'refs/heads/release-2.18',
            ),
            'Expected master, main, or release-2.18 queue',
        )
        base_branch = group['base_ref'].removeprefix('refs/heads/')
        require(
            matches(
                rf'refs/heads/gh-readonly-queue/{re.escape(base_branch)}/pr-[0-9]+-[^/]+',
                group['head_ref'],
            )
            and group['head_ref'] == value['ref'],
            'Merge group ref mismatch',
        )
        require(
            group['head_sha'] == value['source_sha']
            and matches('[0-9a-f]{40}', group['base_sha']),
            'Merge group SHA mismatch',
        )
    if value['event'] != 'pull_request':
        require(pr is None, 'Unexpected PR identity')
        return value
    fields = {
        'number',
        'head_repository',
        'head_repository_id',
        'head_sha',
        'base_repository',
        'base_repository_id',
        'base_ref',
        'base_sha',
    }
    require(isinstance(pr, dict) and set(pr) == fields, 'Malformed PR identity')
    for key in ('number', 'head_repository_id', 'base_repository_id'):
        require(positive(pr[key]), f'Invalid PR {key}')
    for key in ('head_repository', 'base_repository'):
        require(matches(r'[\w.-]+/[\w.-]+', pr[key]), f'Invalid PR {key}')
    for key in ('head_sha', 'base_sha'):
        require(matches('[0-9a-f]{40}', pr[key]), f'Invalid PR {key}')
    require(
        isinstance(pr['base_ref'], str) and bool(pr['base_ref']),
        'Invalid base ref',
    )
    require(
        pr['base_repository'] == value['repository']
        and pr['base_repository_id'] == value['repository_id'],
        'PR base repository mismatch',
    )
    require(
        value['ref'] == f'refs/pull/{pr["number"]}/merge', 'Expected merge ref'
    )
    return value


def environment_identity(environ=None, checkout=True):
    env = os.environ if environ is None else environ
    event = json.loads(Path(env['GITHUB_EVENT_PATH']).read_text())
    value = {
        'version': 1,
        'repository': env['GITHUB_REPOSITORY'],
        'repository_id': int(env['GITHUB_REPOSITORY_ID']),
        'event': env['GITHUB_EVENT_NAME'],
        'ref': env['GITHUB_REF'],
        'source_sha': env['GITHUB_SHA'],
        'run_id': int(env['GITHUB_RUN_ID']),
        'run_attempt': int(env['GITHUB_RUN_ATTEMPT']),
        'pr': None,
    }
    if value['event'] == 'pull_request':
        pr = event['pull_request']
        value['pr'] = {'number': pr['number']}
        for side in ('head', 'base'):
            value['pr'][side + '_repository'] = pr[side]['repo']['full_name']
            value['pr'][side + '_repository_id'] = pr[side]['repo']['id']
            value['pr'][side + '_sha'] = pr[side]['sha']
        value['pr']['base_ref'] = pr['base']['ref']
    if value['event'] == 'merge_group':
        group = event['merge_group']
        value['merge_group'] = {
            key: group[key]
            for key in ('head_sha', 'head_ref', 'base_sha', 'base_ref')
        }
    if value['event'] == 'workflow_dispatch':
        inputs = event.get('inputs') or {}
        require(isinstance(inputs, dict), 'Malformed dispatch inputs')
        if queue_identity(value) or any(
            inputs.get(key)
            for key in ('queue_head_sha', 'queue_base_ref', 'queue_base_sha')
        ):
            value['merge_group'] = {
                'head_sha': inputs.get('queue_head_sha'),
                'head_ref': value['ref'],
                'base_sha': inputs.get('queue_base_sha'),
                'base_ref': f'refs/heads/{inputs.get("queue_base_ref", "")}',
            }
    validate_identity(value)
    if checkout:
        actual = subprocess.check_output(
            ['git', 'rev-parse', 'HEAD'], text=True
        ).strip()
        require(
            actual == value['source_sha'], 'Checkout does not equal GITHUB_SHA'
        )
    return value


def same_source(
    producer: dict, consumer: dict, api: GitHub | None = None
) -> None:
    validate_identity(producer)
    validate_identity(consumer)
    for field in ('repository', 'repository_id', 'source_sha', 'ref', 'pr'):
        require(
            producer[field] == consumer[field], f'Producer {field} mismatch'
        )
    events = source_events(consumer)
    require(producer['event'] in events, 'Producer event mismatch')
    old = producer.get('merge_group')
    new = consumer.get('merge_group')
    if old == new:
        return
    # A prior entry can merge while this exact queue commit stays live.
    # Verify both immutable bases, including on imported readiness outputs.
    require(
        api is not None
        and queue_identity(producer)
        and queue_identity(consumer)
        and old
        and new
        and dict(old, base_sha=new['base_sha']) == new
        and api.contains(old['base_sha'], consumer['source_sha'])
        and api.contains(new['base_sha'], consumer['source_sha']),
        'Producer merge group mismatch',
    )


def producer_recovery(identity):
    if queue_identity(identity):
        return (
            'check the queue base before retrying. If stale, do not rerun. '
            'Follow the fresh dispatch procedure in docs/agents/ci.md#recover-from-a-stale-queue-base'
        )
    return 'rerun the complete producer, then consumers'


def validate_run(run, identity, *, check_conclusion=True):
    validate_identity(identity)
    require(isinstance(run, dict), 'Malformed run')
    for field, expected in (
        ('id', identity['run_id']),
        ('run_attempt', identity['run_attempt']),
        ('event', identity['event']),
        ('path', WORKFLOW),
    ):
        require(run.get(field) == expected, f'Producer run {field} mismatch')
    repo, head, pr = (
        run.get('repository') or {},
        run.get('head_repository') or {},
        identity['pr'],
    )
    require(
        repo.get('id') == identity['repository_id']
        and repo.get('full_name') == identity['repository'],
        'Producer repository mismatch',
    )
    require(
        run.get('head_sha')
        == (pr['head_sha'] if pr else identity['source_sha']),
        'Producer head SHA mismatch',
    )
    require(
        head.get('id')
        == (pr['head_repository_id'] if pr else identity['repository_id'])
        and head.get('full_name')
        == (pr['head_repository'] if pr else identity['repository']),
        'Producer head repository mismatch',
    )
    if queue_identity(identity):
        require(
            run.get('head_branch')
            == identity['ref'].removeprefix('refs/heads/'),
            'Producer queue branch mismatch',
        )
    # Real fork runs can have pull_requests: []; never require a populated array.
    require(
        run.get('status')
        in (
            'queued',
            'in_progress',
            'completed',
            'waiting',
            'pending',
            'requested',
        ),
        'Unknown producer status',
    )
    if check_conclusion and run['status'] == 'completed':
        require(
            run.get('conclusion') == 'success',
            f'Producer failed ({run.get("conclusion")}); {producer_recovery(identity)}',
        )


def may_hide_next_page(
    suffix: str, document: object, next_page: str | None
) -> bool:
    """Tell whether a stored page could end a listing that has since grown.

    GitHub's ETag covers a page's body, not its Link header. A last page
    that gains a successor without changing itself still returns 304,
    and the stored page would end pagination before the new one. Such a
    page is read unconditionally. A bare array shows nothing about being
    full. A counted listing has total_count in every page, so growth
    changes the body; its last page is still read again when it is full.
    """
    if next_page is not None:
        return False
    if isinstance(document, list):
        return True
    if not isinstance(document, dict) or 'total_count' not in document:
        return False
    size = re.search(r'[?&]per_page=([0-9]+)', suffix)
    return size is None or any(
        isinstance(value, list) and len(value) >= int(size[1])
        for value in document.values()
    )


class GitHub:
    def __init__(self, repository, revalidation: Path | None = None):
        require(
            matches(r'[\w.-]+/[\w.-]+', repository), 'Invalid API repository'
        )
        self.prefix = f'repos/{repository}'
        self.deadline = None
        self.polling = False
        self.pages = {}
        self.run_cache = {}
        self.ancestors = set()
        # Job-local file that lets a later step revalidate this step's run read.
        self.revalidation = revalidation
        self.accounting = RequestAccounting()

    def request(self, suffix, pages=False, binary=False):
        if binary:
            status, _, body = self.response(suffix, binary=True)
            require(status != 304, 'Uncached API 304 response')
            return body
        if not pages:
            return self.page(suffix, cache=False)[0]
        documents, visited = [], set()
        while suffix is not None:
            require(suffix not in visited, 'Repeated API pagination page')
            visited.add(suffix)
            document, suffix = self.page(suffix, cache=False)
            documents.append(document)
        return documents

    def response(self, suffix, etag=None, binary=False):
        command = ['gh', 'api', f'{self.prefix}/{suffix}', '--include']
        if etag:
            command += ['-H', f'If-None-Match: {etag}']
        if binary:
            command += ['--allow-escape-sequences']
        remaining = (
            90 if self.deadline is None else self.deadline - time.monotonic()
        )
        if remaining <= 0:
            raise APIError('GitHub API wait deadline reached')
        with self.accounting.observe(suffix) as observation:
            try:
                result = subprocess.run(
                    command,
                    stdout=subprocess.PIPE,
                    stderr=subprocess.PIPE,
                    timeout=min(90, remaining),
                    check=False,
                )
            except (OSError, subprocess.TimeoutExpired) as error:
                raise APIError('GitHub API unavailable') from error
            header, separator, body = result.stdout.partition(b'\r\n\r\n')
            if not separator:
                header, separator, body = result.stdout.partition(b'\n\n')
            lines = header.decode('utf-8', errors='replace').splitlines()
            valid_status = lines and re.match(
                r'HTTP/[^ ]+ [0-9]{3}(?: |$)', lines[0]
            )
            if result.returncode and not valid_status:
                raise APIError('GitHub API transport unavailable')
            require(valid_status, 'Malformed API HTTP response')
            status = int(lines[0].split()[1])
            observation['status'] = status
            headers = observation['headers']
            for line in lines[1:]:
                name, colon, value = line.partition(':')
                require(bool(colon), 'Malformed API HTTP header')
                headers[name.lower()] = value.strip()
            if status in (403, 429):
                delay = 60
                try:
                    if 'retry-after' in headers:
                        delay = float(headers['retry-after'])
                    elif headers.get('x-ratelimit-remaining') == '0':
                        delay = (
                            float(headers['x-ratelimit-reset']) - time.time()
                        )
                except (ValueError, KeyError):
                    pass
                delay = max(1, delay) if math.isfinite(delay) else 60
                raise APIError('GitHub API rate limited', retry_after=delay)
            if status == 304:
                return status, headers, body
            if result.returncode or status != 200:
                raise APIError(
                    f'GitHub API request failed: {suffix.split("?")[0]}'
                )
            require(bool(separator), 'Missing API response body')
            return status, headers, body

    def conditional_page(self, suffix):
        return self.page(suffix, cache=True)

    def page(self, suffix, cache):
        cached = self.pages.get(suffix) if cache else None
        if cached and may_hide_next_page(suffix, cached[1], cached[2]):
            cached = None
        status, headers, body = self.response(
            suffix, cached[0] if cached else None
        )
        if status == 304:
            require(cached is not None, 'Uncached API 304 response')
            return cached[1], cached[2]
        try:
            document = json.loads(body)
        except (ValueError, UnicodeError) as error:
            raise InvalidEvidence('Malformed API JSON') from error
        next_page = None
        for link in headers.get('link', '').split(','):
            if 'rel="next"' in link:
                match = re.fullmatch(
                    r'\s*<https://api\.github\.com/([^>]+)>;\s*rel="next"\s*',
                    link,
                )
                require(match is not None, 'Unsafe API pagination link')
                prefix = self.prefix + '/'
                require(
                    match[1].startswith(prefix + suffix.split('?')[0] + '?'),
                    'Unexpected API pagination path',
                )
                next_page = match[1][len(prefix) :]
        if cache:
            self.pages[suffix] = (headers.get('etag'), document, next_page)
        return document, next_page

    def listing(self, suffix, key, *, require_complete=False):
        if self.polling:
            pages, visited = [], set()
            while suffix is not None:
                require(suffix not in visited, 'Repeated API pagination page')
                visited.add(suffix)
                page, suffix = self.conditional_page(suffix)
                pages.append(page)
        else:
            pages = self.request(suffix, pages=True)
        require(isinstance(pages, list), 'Malformed API pages')
        result = []
        for page in pages:
            require(
                isinstance(page, dict) and isinstance(page.get(key), list),
                'Malformed API list',
            )
            require(
                all(isinstance(item, dict) for item in page[key]),
                'Malformed API entry',
            )
            result.extend(page[key])
        if require_complete:
            require(
                pages
                and all(
                    type(page.get('total_count')) is int
                    and page['total_count'] == len(result)
                    for page in pages
                ),
                'Incomplete retry artifact inventory',
            )
        return result

    def contains(self, base: str, head: str) -> bool:
        require(
            matches('[0-9a-f]{40}', base) and matches('[0-9a-f]{40}', head),
            'Invalid comparison SHA',
        )
        if (base, head) not in self.ancestors:
            # Ancestry is in the first response. Never follow commit-list links.
            status, _, body = self.response(
                f'compare/{base}...{head}?per_page=1'
            )
            require(status == 200, 'Missing queue comparison')
            try:
                result = json.loads(body)
            except (ValueError, UnicodeError) as error:
                raise InvalidEvidence('Malformed queue comparison') from error
            if not (
                isinstance(result, dict)
                and result.get('status') == 'ahead'
                and result.get('behind_by') == 0
                and isinstance(result.get('merge_base_commit'), dict)
                and result['merge_base_commit'].get('sha') == base
            ):
                return False
            self.ancestors.add((base, head))
        return True

    def runs(self, sha):
        require(matches('[0-9a-f]{40}', sha), 'Invalid lookup SHA')
        return self.listing(
            f'actions/workflows/ci-images.yml/runs?head_sha={sha}&per_page=100',
            'workflow_runs',
        )

    def run(self, run_id):
        require(positive(run_id), 'Invalid run ID')
        if self.polling:
            cached = self.run_cache.get(run_id)
            if cached and time.monotonic() - cached[0] < 30:
                return cached[1]
            run, _ = self.conditional_page(f'actions/runs/{run_id}')
            self.run_cache[run_id] = (time.monotonic(), run)
            return run
        if self.revalidation is None:
            return self.request(f'actions/runs/{run_id}')
        return self.revalidated(f'actions/runs/{run_id}')

    def revalidated(self, suffix: str) -> dict:
        """Read with the ETag an earlier step of this job stored for the URL.

        GitHub answers every call. A 304 confirms the response that step
        read with the same token, and is not charged to the hourly
        request limit. Callers validate the returned document exactly
        like a new response.
        """
        path = self.revalidation
        try:
            require(not path.is_symlink(), 'Unsafe revalidation path')
            etag, document, digest = json.loads(path.read_text())[suffix]
            require(
                isinstance(etag, str)
                and etag
                and isinstance(document, dict)
                and revalidation_entry(etag, document)[2] == digest,
                'Malformed revalidation entry',
            )
            self.pages[suffix] = (etag, document, None)
        except (OSError, ValueError, KeyError, TypeError):
            # A missing or damaged entry is a miss, never a response.
            self.pages.pop(suffix, None)
        document, _ = self.page(suffix, cache=True)
        etag = self.pages.pop(suffix)[0]
        if etag:
            try:
                write_json(path, {suffix: revalidation_entry(etag, document)})
            except OSError:
                pass  # The next read is simply unconditional.
        return document

    def artifacts(self, run_id, *, require_complete=False):
        require(positive(run_id), 'Invalid run ID')
        return self.listing(
            f'actions/runs/{run_id}/artifacts?per_page=100',
            'artifacts',
            require_complete=require_complete,
        )

    def artifact(self, artifact_id):
        require(positive(artifact_id), 'Invalid artifact ID')
        return self.request(f'actions/artifacts/{artifact_id}')

    def document(self, artifact, filename):
        data = self.request(
            f'actions/artifacts/{artifact["id"]}/zip', binary=True
        )
        try:
            with zipfile.ZipFile(io.BytesIO(data)) as archive:
                require(
                    archive.namelist() == [filename],
                    'Unexpected provenance archive files',
                )
                require(
                    archive.getinfo(filename).file_size <= 1024 * 1024,
                    'Oversized provenance document',
                )
                return json.loads(archive.read(filename))
        except (
            zipfile.BadZipFile,
            ValueError,
            KeyError,
            UnicodeError,
        ) as error:
            raise InvalidEvidence('Invalid provenance archive') from error


def artifact_name(image, architecture, attempt):
    suffix = '-arm64' if architecture == 'arm64' else ''
    return f'{image}{suffix}-attempt-{attempt}'


def bundle_name(architecture, attempt):
    return f'ci-images-{architecture}-attempt-{attempt}'


def validate_record_ids(records, identity, architecture):
    bundled = [
        record
        for record in records
        if record['artifact_name']
        == bundle_name(architecture, identity['run_attempt'])
    ]
    if bundled:
        require(
            len(bundled) == len(IMAGES)
            and {record['image'] for record in bundled} == set(IMAGES)
            and len({record['artifact_id'] for record in bundled}) == 1,
            'Incomplete or mixed image bundle',
        )
    individual = [record for record in records if record not in bundled]
    require(
        len({record['artifact_id'] for record in individual})
        == len(individual),
        'Repeated artifact ID',
    )
    require(
        not (
            {record['artifact_id'] for record in individual}
            & {record['artifact_id'] for record in bundled}
        ),
        'Repeated artifact ID',
    )


def filenames(image, architecture):
    require(architecture in ARCHITECTURES, 'Unsupported architecture')
    require(
        image in (*IMAGES, 'tensorboard', 'runtime-base-images'),
        'Unknown image',
    )
    if image == 'runtime-base-images':
        require(architecture == 'amd64', 'Runtime artifact is AMD64 only')
        return ('runtime-base-images.tar', 'modelcar.tar')
    base = image + ('-arm64' if architecture == 'arm64' else '')
    return (
        (base + '.tar', base + '.json')
        if architecture == 'arm64'
        else (base + '.tar',)
    )


def validate_artifact(
    artifact, identity, name, artifact_id=None, *, allow_expired=False
):
    require(
        isinstance(artifact, dict) and positive(artifact.get('id')),
        'Invalid artifact ID',
    )
    require(
        artifact_id is None or artifact['id'] == artifact_id,
        'Artifact ID mismatch',
    )
    require(artifact.get('name') == name, 'Artifact name/attempt mismatch')
    require(
        artifact.get('expired') is False
        or (allow_expired and artifact.get('expired') is True),
        f'Artifact expired; {producer_recovery(identity)}',
    )
    require(
        type(artifact.get('size_in_bytes')) is int
        and artifact['size_in_bytes'] > 0,
        'Empty artifact',
    )
    run, pr = artifact.get('workflow_run') or {}, identity['pr']
    expected = {
        'id': identity['run_id'],
        'repository_id': identity['repository_id'],
        'head_repository_id': pr['head_repository_id']
        if pr
        else identity['repository_id'],
        'head_sha': pr['head_sha'] if pr else identity['source_sha'],
    }
    for field, value in expected.items():
        require(run.get(field) == value, f'Artifact {field} mismatch')
    return artifact


def named_artifact(artifacts, identity, name):
    found = [a for a in artifacts if a.get('name') == name]
    require(len(found) <= 1, f'Duplicate artifact {name}')
    if not found:
        error = NotReady(f'Missing {name}')
        error.artifact_name = name
        raise error
    artifact = validate_artifact(found[0], identity, name, allow_expired=True)
    if artifact['expired']:
        raise UnavailableArtifact(
            f'Artifact expired; {producer_recovery(identity)}',
            name,
            artifact['id'],
        )
    return artifact


def checksum(path):
    require(
        path.is_file() and not path.is_symlink() and path.stat().st_size > 0,
        f'Missing, empty or unsafe file {path.name}',
    )
    digest = hashlib.sha256()
    with path.open('rb') as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b''):
            digest.update(chunk)
    return digest.hexdigest()


def provenance_name(image, architecture):
    return (
        filenames(image, architecture)[0].removesuffix('.tar')
        + '.provenance.json'
    )


def make_record(identity, architecture, image, directory):
    validate_identity(identity)
    return {
        'version': 2,
        'identity': identity,
        'architecture': architecture,
        'image': image,
        'files': {
            name: checksum(directory / name)
            for name in filenames(image, architecture)
        },
    }


def artifact_index(artifacts):
    """Index one fresh run snapshot; never retain this map between phases."""
    require(isinstance(artifacts, list), 'Malformed artifact snapshot')
    indexed = {}
    for artifact in artifacts:
        require(
            isinstance(artifact, dict) and positive(artifact.get('id')),
            'Malformed artifact snapshot entry',
        )
        require(
            artifact['id'] not in indexed, 'Duplicate artifact ID in snapshot'
        )
        indexed[artifact['id']] = artifact
    return indexed


def validate_record(record, identity, architecture, image, artifacts=None):
    fields = {
        'identity',
        'architecture',
        'image',
        'artifact_id',
        'artifact_name',
        'provenance',
        'files',
    }
    require(
        isinstance(record, dict) and set(record) == fields,
        'Malformed image record',
    )
    require(record['identity'] == identity, 'Mixed source or producer attempt')
    require(
        record['architecture'] == architecture and record['image'] == image,
        'Image/architecture mismatch',
    )
    name = artifact_name(image, architecture, identity['run_attempt'])
    if image in IMAGES and record['artifact_name'] == bundle_name(
        architecture, identity['run_attempt']
    ):
        name = record['artifact_name']
    require(record['artifact_name'] == name, 'Record artifact name mismatch')
    require(
        record['provenance'] == provenance_name(image, architecture),
        'Provenance filename mismatch',
    )
    files = record['files']
    require(
        isinstance(files, dict)
        and set(files) == set(filenames(image, architecture)),
        'File inventory mismatch',
    )
    require(
        all(
            digest is None or matches('[0-9a-f]{64}', digest)
            for digest in files.values()
        ),
        'Invalid checksum',
    )
    require(positive(record['artifact_id']), 'Invalid record artifact ID')
    if artifacts is not None:
        validate_artifact(
            artifacts.get(record['artifact_id']),
            identity,
            name,
            record['artifact_id'],
        )
    return record


def make_manifest(identity, architecture, records, api, artifacts=None):
    require(
        isinstance(records, list) and len(records) == len(IMAGES),
        'Incomplete image record set',
    )
    by_image = {
        record.get('image'): record
        for record in records
        if isinstance(record, dict)
    }
    require(set(by_image) == set(IMAGES), 'Duplicate or missing image record')
    if artifacts is None:
        validate_run(api.run(identity['run_id']), identity)
        artifacts = artifact_index(api.artifacts(identity['run_id']))
    ordered = [
        validate_record(
            by_image[image], identity, architecture, image, artifacts
        )
        for image in IMAGES
    ]
    validate_record_ids(ordered, identity, architecture)
    return {
        'version': 1,
        'identity': identity,
        'architecture': architecture,
        'records': ordered,
    }


def revalidation_path(state: Path) -> Path:
    """Sidecar of the resolver state, in the same job-local directory."""
    return state.with_name(state.name + '.revalidation.json')


def revalidation_entry(etag: str, document: dict) -> list:
    """Bind a stored response to its ETag so damage is a miss, not a 304."""
    content = json.dumps([etag, document], sort_keys=True).encode()
    return [etag, document, hashlib.sha256(content).hexdigest()]


def write_json(path, value):
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary = path.with_name(path.name + '.tmp')
    temporary.write_text(json.dumps(value, indent=2) + '\n')
    temporary.replace(path)


def candidate_runs(runs, consumer):
    result = []
    pr = consumer['pr']
    events = source_events(consumer)
    for run in runs:
        require(isinstance(run, dict), 'Malformed producer run')
        if run.get('event') not in events or run.get('head_sha') != (
            pr['head_sha'] if pr else consumer['source_sha']
        ):
            continue
        repo, head = (
            run.get('repository') or {},
            run.get('head_repository') or {},
        )
        if (
            repo.get('id') != consumer['repository_id']
            or repo.get('full_name') != consumer['repository']
        ):
            continue
        if head.get('id') != (
            pr['head_repository_id'] if pr else consumer['repository_id']
        ):
            continue
        if queue_identity(consumer) and run.get('head_branch') != consumer[
            'ref'
        ].removeprefix('refs/heads/'):
            continue
        require(
            positive(run.get('id')) and positive(run.get('run_attempt')),
            'Malformed matching run ID/attempt',
        )
        require(run.get('path') == WORKFLOW, 'Unexpected producer workflow')
        result.append(run)
    return sorted(result, key=lambda run: run['id'], reverse=True)


def validate_state(
    state: dict, consumer: dict, architecture: str, api: GitHub | None = None
) -> dict:
    require(
        isinstance(state, dict)
        and set(state)
        == {'consumer', 'identity', 'architecture', 'sets', 'last_kind'},
        'Malformed state',
    )
    require(
        state['consumer'] == consumer and state['architecture'] == architecture,
        'State consumer/architecture mismatch',
    )
    same_source(state['identity'], consumer, api)
    require(isinstance(state['sets'], dict), 'Malformed state sets')
    return state


def load_state(
    path: Path, consumer: dict, architecture: str, api: GitHub | None = None
) -> dict | None:
    if not path.exists():
        return None
    require(not path.is_symlink(), 'Unsafe state path')
    return validate_state(
        json.loads(path.read_text()), consumer, architecture, api
    )


def retry_age_seconds(timestamp, observed):
    if not isinstance(timestamp, str):
        return None
    try:
        parsed = datetime.fromisoformat(timestamp.replace('Z', '+00:00'))
        if parsed.tzinfo is not None and parsed.timestamp() <= observed:
            return int(observed - parsed.timestamp())
    except (ValueError, OverflowError, OSError):
        pass
    return None


def preflight_retry_artifacts(api, producer, consumer, architecture, records):
    # Require a complete, fresh inventory before interpreting an omitted ID.
    artifacts = artifact_index(
        api.artifacts(producer['run_id'], require_complete=True)
    )
    require(
        all(
            isinstance(a.get('name'), str) and a['name']
            for a in artifacts.values()
        ),
        'Incomplete retry artifact names',
    )
    run = api.run(producer['run_id'])
    validate_run(run, producer)
    unavailable = []
    observed = time.time()
    for name, artifact_id in records.items():
        artifact = artifacts.get(artifact_id)
        if artifact_id is None:
            matches = [a for a in artifacts.values() if a.get('name') == name]
            require(len(matches) <= 1, 'Duplicate retry artifact name')
            if matches:
                artifact = matches[0]
                artifact_id = artifact['id']
        if artifact is None:
            require(
                not any(a.get('name') == name for a in artifacts.values()),
                'Retry artifact name has a different immutable ID',
            )
            reason = 'missing'
        else:
            validate_artifact(
                artifact, producer, name, artifact_id, allow_expired=True
            )
            reason = 'expired' if artifact['expired'] else None
        if reason:
            unavailable.append((artifact_id, name, reason))
        print(
            'Shared image retry preflight '
            + json.dumps(
                {
                    'producer_run_id': producer['run_id'],
                    'producer_attempt': producer['run_attempt'],
                    'consumer_run_id': consumer['run_id'],
                    'consumer_attempt': consumer['run_attempt'],
                    'artifact_id': artifact_id,
                    'artifact_name': name,
                    'availability': reason or 'available',
                    'artifact_age_seconds': retry_age_seconds(
                        (artifact or {}).get('created_at'), observed
                    ),
                    'producer_attempt_age_seconds': retry_age_seconds(
                        run.get('run_started_at'), observed
                    ),
                },
                separators=(',', ':'),
            ),
            file=sys.stderr,
        )
    if unavailable:
        artifact_id, name, reason = unavailable[0]
        if run['status'] == 'completed':
            # Report one concrete blocker. The trusted controller independently
            # verifies this hint against live run and artifact metadata.
            evidence = json.dumps(
                {
                    'version': 1,
                    'producer': producer,
                    'consumer': consumer,
                    'architecture': architecture,
                    'reason': reason,
                    'artifact_id': artifact_id,
                    'artifact_name': name,
                },
                separators=(',', ':'),
            ).replace('%', '%25')
            print(
                '::error file=.github/resources/scripts/shared_ci_images.py,line=1,'
                'title=KFP shared image artifact unavailable::' + evidence,
                file=sys.stderr,
            )
        message = f'Pinned retry artifact {name} is {reason}'
        if queue_identity(consumer):
            message += f'; {producer_recovery(consumer)}'
        raise InvalidEvidence(message)
    return artifacts


def import_ready_state(
    value,
    consumer,
    architecture,
    kind,
    *,
    api=None,
    retry_cache=None,
    diagnose_download=False,
):
    """Reuse readiness outputs safely on failed-job-only workflow retries."""
    state = json.loads(value)
    require(isinstance(state, dict), 'Malformed readiness state')
    previous = state.get('consumer')
    validate_identity(previous)
    validate_state(state, previous, architecture, api)
    expected = dict(consumer, run_attempt=previous['run_attempt'])
    require(
        previous == expected
        and previous['run_attempt'] <= consumer['run_attempt'],
        'Readiness consumer run/source mismatch',
    )
    require(
        all(selected in state['sets'] for selected in selected_kinds(kind)),
        'Readiness is missing the selected set',
    )
    require(set(state['sets']) <= set(IMAGE_SETS), 'Unknown readiness set')
    for selected, records in state['sets'].items():
        images = IMAGE_SETS[selected]
        require(isinstance(records, list), 'Malformed readiness records')
        require(
            len(records) == len(images)
            and {
                record.get('image')
                for record in records
                if isinstance(record, dict)
            }
            == set(images),
            'Incomplete readiness set',
        )
        for record in records:
            validate_record(
                record, state['identity'], architecture, record['image']
            )
        validate_record_ids(records, state['identity'], architecture)
    if previous['run_attempt'] < consumer['run_attempt'] or (
        diagnose_download and consumer['run_attempt'] > 1
    ):
        require(
            api is not None, 'Retry readiness needs live artifact preflight'
        )
        # Prepare can publish several kinds to the same job. A positive local
        # hint avoids repeating the inventory for a later download. It never
        # replaces verification after hashing or authorizes a rebuild.
        fingerprint = hashlib.sha256(
            f'{consumer["run_attempt"]}:{value}'.encode()
        ).hexdigest()
        marker = (
            retry_cache.with_name(retry_cache.name + '-' + fingerprint)
            if retry_cache
            else None
        )
        cached = marker and marker.is_file() and not marker.is_symlink()
        if not cached:
            selected = {
                r['artifact_name']: r['artifact_id']
                for key in selected_kinds(kind)
                for r in state['sets'][key]
            }
            require(
                len(set(selected.values())) == len(selected),
                'Different retry artifacts share an ID',
            )
            producer = state['identity']
            artifacts = preflight_retry_artifacts(
                api, producer, consumer, architecture, selected
            )
            if marker is not None:
                # Only cache if *every* kind in this readiness output is still
                # available, including sets this call did not need.
                try:
                    for records in state['sets'].values():
                        for record in records:
                            validate_artifact(
                                artifacts.get(record['artifact_id']),
                                producer,
                                record['artifact_name'],
                                record['artifact_id'],
                            )
                except InvalidEvidence:
                    pass
                else:
                    # Positive hints are optional. Never follow an existing link.
                    with contextlib.suppress(
                        FileExistsError, FileNotFoundError
                    ):
                        marker.touch(exist_ok=False)
    state['consumer'] = consumer
    state['last_kind'] = kind
    return state


def resolve_once(
    api,
    consumer,
    architecture,
    kind,
    state,
    pin=None,
    require_bundle=False,
    unrelated_attempts=None,
    select_attempt=None,
):
    run = None
    artifacts = None
    try:
        if state:
            identity = state['identity']
            run = api.run(identity['run_id'])
            validate_run(run, identity)
        else:
            sha = (
                consumer['pr']['head_sha']
                if consumer['pr']
                else consumer['source_sha']
            )
            runs = candidate_runs(api.runs(sha), consumer)
            if unrelated_attempts is None:
                unrelated_attempts = set()
            for run in runs:
                attempt = (run['id'], run['run_attempt'])
                if attempt in unrelated_attempts:
                    continue
                identity = dict(
                    consumer,
                    run_id=run['id'],
                    run_attempt=run['run_attempt'],
                    event=run['event'],
                )
                # A head SHA can belong to multiple PRs or merge revisions.
                # Validate provenance before judging an unrelated run's result.
                validate_run(run, identity, check_conclusion=False)
                if select_attempt is not None:
                    select_attempt(attempt)
                artifacts = api.artifacts(run['id'])
                source = named_artifact(
                    artifacts,
                    identity,
                    f'ci-image-source-attempt-{run["run_attempt"]}',
                )
                identity = api.document(source, 'source.json')
                validate_run(run, identity, check_conclusion=False)
                try:
                    same_source(identity, consumer, api)
                except InvalidEvidence:
                    # Only a valid, API-bound source proves this run unrelated.
                    # Missing or malformed provenance above must fail closed.
                    unrelated_attempts.add(attempt)
                    continue
                validate_run(run, identity)
                break
            else:
                # A completed run for another merge revision cannot start
                # the publication grace for the producer we are waiting for.
                run = None
                raise NotReady(
                    f'No matching producer for checkout {consumer["source_sha"]}; '
                    'run ci-images.yml for this revision'
                )
            state = {
                'consumer': consumer,
                'identity': identity,
                'architecture': architecture,
                'sets': {},
                'last_kind': kind,
            }
            # Persist only validated identity, before waiting for any image set.
            # Future polls must not rediscover/reselect another run or attempt.
            if pin is not None:
                pin(state)
        if artifacts is None:
            artifacts = api.artifacts(identity['run_id'])
        images = (
            (*IMAGES, 'runtime-base-images')
            if kind == 'all'
            else IMAGE_SETS[kind]
        )
        records = []
        for image in images:
            artifact = named_artifact(
                artifacts,
                identity,
                bundle_name(architecture, identity['run_attempt'])
                if require_bundle and image in IMAGES
                else artifact_name(
                    image, architecture, identity['run_attempt']
                ),
            )
            records.append(
                {
                    'identity': identity,
                    'architecture': architecture,
                    'image': image,
                    'artifact_id': artifact['id'],
                    'artifact_name': artifact['name'],
                    'provenance': provenance_name(image, architecture),
                    'files': dict.fromkeys(filenames(image, architecture)),
                }
            )
        polling = getattr(api, 'polling', False)
        api.polling = False
        try:
            validate_run(api.run(identity['run_id']), identity)
        finally:
            api.polling = polling
        if kind == 'all':
            state['sets']['images'] = records[:-1]
            state['sets']['runtime'] = records[-1:]
        else:
            state['sets'][kind] = records
        state['last_kind'] = kind
        return state
    except NotReady as error:
        if run is not None and run.get('status') == 'completed':
            error.completed_producer = (run['id'], run['run_attempt'])
        raise


def resolve(
    api,
    consumer,
    architecture,
    kind,
    path,
    timeout=2400,
    poll=10,
    clock=time.monotonic,
    sleep=time.sleep,
    require_bundle=False,
):
    require(timeout > 0 and poll > 0, 'Wait bounds must be positive')
    state = load_state(path, consumer, architecture, api)
    started = clock()
    deadline = started + timeout
    poll_delay = poll
    unrelated_attempts = set()
    publication_deadline = None
    missing_artifact = None
    completed_producer = None
    previous_deadline = getattr(api, 'deadline', None)
    previous_polling = getattr(api, 'polling', False)
    api.polling = True

    def select_attempt(attempt):
        nonlocal completed_producer, publication_deadline, missing_artifact
        if completed_producer is not None and attempt != completed_producer:
            # The old attempt's publication budget cannot bound API calls or
            # retries for a newly discovered producer.
            completed_producer = None
            publication_deadline = None
            missing_artifact = None
            api.deadline = deadline

    try:
        while True:
            api.deadline = min(deadline, publication_deadline or deadline)
            try:
                state = resolve_once(
                    api,
                    consumer,
                    architecture,
                    kind,
                    state,
                    pin=lambda pinned: write_json(path, pinned),
                    unrelated_attempts=unrelated_attempts,
                    select_attempt=select_attempt,
                    require_bundle=require_bundle,
                )
                write_json(path, state)
                return state
            except (NotReady, APIError) as error:
                state = load_state(path, consumer, architecture, api)
                if (
                    isinstance(error, NotReady)
                    and error.completed_producer != completed_producer
                ):
                    completed_producer = error.completed_producer
                    publication_deadline = (
                        clock() + 60 if completed_producer is not None else None
                    )
                if isinstance(error, NotReady):
                    missing_artifact = error.artifact_name
                effective_deadline = min(
                    deadline, publication_deadline or deadline
                )
                now = clock()
                remaining = effective_deadline - now
                if remaining <= 0:
                    if (
                        publication_deadline is not None
                        and clock() >= publication_deadline
                    ):
                        message = (
                            'Completed producer is missing current-attempt artifacts after '
                            f'60 seconds; {producer_recovery(consumer)}'
                        )
                        if missing_artifact:
                            raise UnavailableArtifact(
                                message, missing_artifact
                            ) from error
                        raise InvalidEvidence(message) from error
                    raise InvalidEvidence(
                        f'Timed out waiting for shared CI images: {error}'
                    ) from error
                print(f'Waiting for shared CI images: {error}', file=sys.stderr)
                # Allow fast publication in the first minute. Once the producer
                # is pinned, spend fewer reads waiting for long-running builds.
                if (
                    state
                    and isinstance(error, NotReady)
                    and completed_producer is None
                    and now - started >= 60
                ):
                    # Back off in whole polling intervals and resume the base
                    # sleep interval in the final minute.
                    max_delay = min(poll_delay * 2, 60, remaining - 60)
                    poll_delay = poll * max(1, max_delay // poll)
                else:
                    poll_delay = poll
                sleep(
                    min(
                        max(poll_delay, getattr(error, 'retry_after', 0)),
                        remaining,
                    )
                )
    except UnavailableArtifact as error:
        # Without the source document a PR head alone cannot identify the tested
        # merge commit. Only validated, persisted pins can nominate a producer.
        if consumer['run_attempt'] > 1 and not error.name.startswith(
            'ci-image-source-'
        ):
            pinned = load_state(path, consumer, architecture, api)
            if pinned:
                api.polling = False
                confirmation_deadline = time.monotonic() + 15
                api.deadline = min(
                    previous_deadline or confirmation_deadline,
                    confirmation_deadline,
                )
                preflight_retry_artifacts(
                    api,
                    pinned['identity'],
                    consumer,
                    architecture,
                    {error.name: error.artifact_id},
                )
        raise
    finally:
        api.deadline = previous_deadline
        api.polling = previous_polling
        if isinstance(api, GitHub):
            api.pages.clear()
            api.run_cache.clear()


def selected_kinds(kind):
    require(kind in (*IMAGE_SETS, 'all'), 'Unknown image selection')
    return ('runtime', 'images') if kind == 'all' else (kind,)


def emit_outputs(path, state, kind):
    records = [
        record
        for selected in selected_kinds(kind)
        for record in state['sets'][selected]
    ]
    names = [
        name
        for record in records
        for name in (*record['files'], record['provenance'])
    ]
    with path.open('a') as stream:
        stream.write(
            f'run-id={state["identity"]["run_id"]}\nrepository={state["identity"]["repository"]}\n'
            f'run-attempt={state["identity"]["run_attempt"]}\n'
        )
        stream.write(
            'artifact-ids='
            + ','.join(
                dict.fromkeys(str(record['artifact_id']) for record in records)
            )
            + '\n'
        )
        stream.write(
            'required-files<<SHARED_CI_FILES\n'
            + '\n'.join(names)
            + '\nSHARED_CI_FILES\n'
        )


def verify(api, state, consumer, directory, layout, kind=None):
    kind = kind or state['last_kind']
    identity, architecture = state['identity'], state['architecture']
    require(state['consumer'] == consumer, 'State consumer changed')
    same_source(identity, consumer, api)
    records = []
    kinds = selected_kinds(kind)
    for selected in kinds:
        require(selected in state['sets'], 'Missing selected set')
        selected_records = state['sets'][selected]
        require(
            isinstance(selected_records, list), 'Malformed selected records'
        )
        expected = IMAGE_SETS[selected]
        require(
            len(selected_records) == len(expected)
            and all(isinstance(record, dict) for record in selected_records)
            and {record.get('image') for record in selected_records}
            == set(expected),
            'Incomplete selected image set',
        )
        for record in selected_records:
            validate_record(record, identity, architecture, record['image'])
        records.extend(selected_records)
    validate_record_ids(records, identity, architecture)
    require(
        directory.is_dir() and not directory.is_symlink(),
        'Unsafe download directory',
    )
    verified = []
    for record in records:
        document_path = directory / record['provenance']
        require(
            document_path.is_file()
            and not document_path.is_symlink()
            and document_path.stat().st_size <= 1024 * 1024,
            'Missing or unsafe bundled provenance',
        )
        document = json.loads(document_path.read_text())
        require(
            isinstance(document, dict)
            and set(document)
            == {'version', 'identity', 'architecture', 'image', 'files'},
            'Malformed bundled provenance',
        )
        require(document['version'] == 2, 'Unsupported provenance version')
        for field in ('identity', 'architecture', 'image'):
            require(
                document[field] == record[field],
                'Bundled provenance identity mismatch',
            )
        enriched = dict(record, files=document['files'])
        validate_record(enriched, identity, architecture, record['image'])
        for name, expected in enriched['files'].items():
            require(
                expected is not None and checksum(directory / name) == expected,
                f'Checksum mismatch: {name}',
            )
        verified.append(enriched)
    records = verified
    # The resolver already bound immutable IDs. Check remote availability once,
    # after hashing, then recheck the attempt immediately before accepting files.
    indexed = artifact_index(api.artifacts(identity['run_id']))
    if 'images' in kinds:
        make_manifest(
            identity,
            architecture,
            [record for record in records if record['image'] in IMAGES],
            api,
            artifacts=indexed,
        )
    if 'runtime' in kinds:
        runtime = next(
            record
            for record in records
            if record['image'] == 'runtime-base-images'
        )
        validate_record(
            runtime, identity, architecture, 'runtime-base-images', indexed
        )
    if 'tensorboard' in kinds:
        viewer = next(
            record for record in records if record['image'] == 'tensorboard'
        )
        validate_record(viewer, identity, architecture, 'tensorboard', indexed)
    validate_run(api.run(identity['run_id']), identity)
    if layout == 'nested' and kind in ('images', 'all'):
        for record in records:
            require(
                not (directory / record['image']).exists(),
                'Destination already exists',
            )
        for record in records:
            target = directory / record['image']
            target.mkdir()
            for name in record['files']:
                (directory / name).replace(target / name)

    for selected in kinds:
        state['sets'][selected] = [
            record
            for record in records
            if record['image'] in IMAGE_SETS[selected]
        ]


def validate_bundle(identity, architecture, directory):
    require(
        directory.is_dir() and not directory.is_symlink(),
        'Unsafe bundle directory',
    )
    expected = {
        name
        for image in IMAGES
        for name in (
            *filenames(image, architecture),
            provenance_name(image, architecture),
        )
    }
    require(
        {entry.name for entry in directory.iterdir()} == expected,
        'Incomplete or unexpected bundle files',
    )
    for image in IMAGES:
        path = directory / provenance_name(image, architecture)
        require(
            path.is_file()
            and not path.is_symlink()
            and path.stat().st_size <= 1024 * 1024,
            'Unsafe bundled provenance',
        )
        document = json.loads(path.read_text())
        require(
            document == make_record(identity, architecture, image, directory),
            'Bundle provenance or checksum mismatch',
        )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest='command', required=True)
    source = commands.add_parser('source')
    source.add_argument('--output', required=True, type=Path)
    record = commands.add_parser('record')
    record.add_argument('--architecture', required=True, choices=ARCHITECTURES)
    record.add_argument(
        '--image',
        required=True,
        choices=(*IMAGES, 'tensorboard', 'runtime-base-images'),
    )
    record.add_argument('--directory', required=True, type=Path)
    record.add_argument('--output', required=True, type=Path)
    bundle = commands.add_parser('bundle')
    bundle.add_argument('--architecture', required=True, choices=ARCHITECTURES)
    bundle.add_argument('--directory', required=True, type=Path)
    resolver = commands.add_parser('resolve')
    resolver.add_argument(
        '--architecture', required=True, choices=ARCHITECTURES
    )
    resolver.add_argument('--kind', required=True, choices=(*IMAGE_SETS, 'all'))
    resolver.add_argument('--state', required=True, type=Path)
    resolver.add_argument('--output', required=True, type=Path)
    resolver.add_argument('--timeout-seconds', type=int, default=2400)
    resolver.add_argument('--poll-seconds', type=int, default=10)
    readiness = commands.add_parser('prepare')
    readiness.add_argument(
        '--architecture', required=True, choices=ARCHITECTURES
    )
    readiness.add_argument('--include-tensorboard', action='store_true')
    readiness.add_argument('--state', required=True, type=Path)
    readiness.add_argument('--output', required=True, type=Path)
    imported = commands.add_parser('import-ready')
    imported.add_argument(
        '--architecture', required=True, choices=ARCHITECTURES
    )
    imported.add_argument('--kind', required=True, choices=(*IMAGE_SETS, 'all'))
    imported.add_argument('--state', required=True, type=Path)
    imported.add_argument('--output', required=True, type=Path)
    diagnose = commands.add_parser('diagnose-download')
    diagnose.add_argument(
        '--architecture', required=True, choices=ARCHITECTURES
    )
    diagnose.add_argument('--kind', required=True, choices=(*IMAGE_SETS, 'all'))
    verifier = commands.add_parser('verify')
    verifier.add_argument('--state', required=True, type=Path)
    verifier.add_argument('--directory', required=True, type=Path)
    verifier.add_argument('--layout', required=True, choices=('nested', 'flat'))
    verifier.add_argument('--kind', choices=(*IMAGE_SETS, 'all'))
    args = parser.parse_args()
    accounting = RequestAccounting()
    try:
        identity = environment_identity()
        api = GitHub(identity['repository'])
        api.accounting = accounting
        if args.command == 'source':
            write_json(args.output, identity)
        elif args.command == 'record':
            write_json(
                args.output,
                make_record(
                    identity,
                    args.architecture,
                    args.image,
                    args.directory,
                ),
            )
        elif args.command == 'bundle':
            validate_bundle(identity, args.architecture, args.directory)
        elif args.command == 'prepare':
            state = resolve(
                api,
                identity,
                args.architecture,
                'all' if args.architecture == 'amd64' else 'images',
                args.state,
                require_bundle=True,
            )
            if args.include_tensorboard:
                state = resolve(
                    api, identity, args.architecture, 'tensorboard', args.state
                )
            with args.output.open('a') as output:
                output.write(
                    'state=' + json.dumps(state, separators=(',', ':')) + '\n'
                )
        elif args.command == 'diagnose-download':
            # A transfer can race with deletion after a successful preflight.
            # Recheck without the job-local hint and preserve the download failure.
            import_ready_state(
                os.environ['SHARED_IMAGE_READY_STATE'],
                identity,
                args.architecture,
                args.kind,
                api=api,
                diagnose_download=True,
            )
        elif args.command == 'import-ready':
            state = import_ready_state(
                os.environ['SHARED_IMAGE_READY_STATE'],
                identity,
                args.architecture,
                args.kind,
                api=api,
                retry_cache=args.state.with_name(
                    args.state.name + '.retry-preflight'
                ),
            )
            write_json(args.state, state)
            emit_outputs(args.output, state, args.kind)
        elif args.command == 'resolve':
            state = resolve(
                api,
                identity,
                args.architecture,
                args.kind,
                args.state,
                args.timeout_seconds,
                args.poll_seconds,
                require_bundle=True,
            )
            emit_outputs(args.output, state, args.kind)
        else:
            architecture = json.loads(args.state.read_text())['architecture']
            state = load_state(args.state, identity, architecture, api)
            require(state is not None, 'Missing resolver state')
            api.revalidation = revalidation_path(args.state)
            verify(api, state, identity, args.directory, args.layout, args.kind)
            write_json(args.state, state)
    except (
        InvalidEvidence,
        APIError,
        KeyError,
        OSError,
        ValueError,
        subprocess.SubprocessError,
    ) as error:
        print(f'::error::{error}', file=sys.stderr)
        return 1
    finally:
        accounting.emit(args.command)
    return 0


if __name__ == '__main__':
    sys.exit(main())
