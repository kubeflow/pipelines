"""Read the Docs API helpers for release automation."""

import json
import time
import urllib.error
import urllib.request
from collections.abc import Callable
from typing import Any

API_BASE = 'https://app.readthedocs.org/api/v3'


class ReadTheDocsError(RuntimeError):
    """Raised when Read the Docs automation cannot complete."""

    def __init__(self, message: str, status_code: int | None = None):
        super().__init__(message)
        self.status_code = status_code


class ReadTheDocsClient:
    """Tiny Read the Docs API v3 client."""

    def __init__(self, token: str, base_url: str = API_BASE):
        self.token = token
        self.base_url = base_url.rstrip('/')

    def request(
        self,
        method: str,
        path: str,
        body: dict[str, object] | None = None,
        expected: tuple[int, ...] = (200,),
    ) -> Any:
        data = None if body is None else json.dumps(body).encode()
        headers = {'Content-Type': 'application/json'}
        if self.token:
            headers['Authorization'] = f'Token {self.token}'
        request = urllib.request.Request(
            f'{self.base_url}{path}',
            data=data,
            method=method,
            headers=headers,
        )
        try:
            response = urllib.request.urlopen(request, timeout=30)
        except urllib.error.HTTPError as error:
            detail = error.read().decode(errors='replace')
            raise ReadTheDocsError(
                f'RTD API {method} {path} failed: HTTP {error.code} {detail}',
                status_code=error.code,
            ) from error
        except urllib.error.URLError as error:
            raise ReadTheDocsError(
                f'RTD API {method} {path} failed: {error.reason}'
            ) from error
        if response.status not in expected:
            raise ReadTheDocsError(
                f'RTD API {method} {path} returned HTTP {response.status}'
            )
        payload = response.read()
        if not payload:
            return None
        return json.loads(payload)

    def sync_versions(self, project: str) -> None:
        self.request(
            'POST', f'/projects/{project}/sync-versions/', expected=(202,)
        )

    def activate_version(self, project: str, version: str) -> None:
        self.request(
            'PATCH',
            f'/projects/{project}/versions/{version}/',
            {'active': True},
            expected=(204,),
        )

    def get_version(self, project: str, version: str) -> dict[str, Any]:
        return self.request('GET', f'/projects/{project}/versions/{version}/')

    def trigger_build(self, project: str, version: str) -> int:
        data = self.request(
            'POST',
            f'/projects/{project}/versions/{version}/builds/',
            expected=(202,),
        )
        build = data['build']
        return int(build['id'] if isinstance(build, dict) else build)

    def get_build(self, project: str, build_id: int) -> dict[str, Any]:
        return self.request('GET', f'/projects/{project}/builds/{build_id}/')

    def patch_project(self, project: str, body: dict[str, object]) -> None:
        self.request('PATCH', f'/projects/{project}/', body, expected=(204,))


def wait_for_build(
    client: ReadTheDocsClient,
    project: str,
    build_id: int,
    sleep: Callable[[float], None] = time.sleep,
) -> dict[str, Any]:
    for _ in range(60):
        build = client.get_build(project, build_id)
        state = build.get('state', {}).get('code')
        print(f'{project} build {build_id} is {state}.')
        if state == 'finished':
            if build.get('success'):
                return build
            raise ReadTheDocsError(
                str(build.get('error') or f'{project} build {build_id} failed')
            )
        sleep(10)
    raise ReadTheDocsError(f'{project} build {build_id} did not finish in time')


def wait_for_version(
    client: ReadTheDocsClient,
    project: str,
    version: str,
    sleep: Callable[[float], None] = time.sleep,
) -> None:
    for _ in range(12):
        print(f'Checking {project} {version}...')
        try:
            client.get_version(project, version)
            print(f'{project} {version} is synced.')
            return
        except ReadTheDocsError as error:
            if error.status_code != 404:
                raise
            sleep(5)
    raise ReadTheDocsError(f'{project} version {version} did not sync in time')


def update_release_docs(
    client: ReadTheDocsClient,
    version: str,
    release_branch: str,
    sleep: Callable[[float], None] = time.sleep,
    *,
    consolidated: bool,
    set_defaults: bool = True,
) -> None:
    """Build and update defaults for the target SDK's documentation
    projects."""
    projects = [
        (
            'kubeflow-pipelines',
            release_branch,
            {
                'default_version': release_branch,
                'default_branch': release_branch,
            },
        ),
    ]
    if not consolidated:
        major_minor = '.'.join(version.split('.')[:2])
        kubernetes_branch = f'kfp-kubernetes-{major_minor}'
        projects.append(
            (
                'kfp-kubernetes',
                kubernetes_branch,
                {'default_version': kubernetes_branch},
            )
        )
    print('Syncing ReadTheDocs versions...')
    for project, _, _ in projects:
        client.sync_versions(project)
    for project, version_slug, _ in projects:
        print(f'Waiting for {project} {version_slug} to sync...')
        wait_for_version(client, project, version_slug, sleep=sleep)
    for project, version_slug, _ in projects:
        print(f'Activating {project} {version_slug}...')
        client.activate_version(project, version_slug)
    for project, version_slug, _ in projects:
        print(f'Triggering {project} {version_slug} build...')
        build_id = client.trigger_build(project, version_slug)
        print(f'Waiting for {project} build {build_id} to finish...')
        wait_for_build(client, project, build_id, sleep=sleep)
    if set_defaults:
        print('Setting ReadTheDocs defaults...')
        for project, _, defaults in projects:
            client.patch_project(project, defaults)


def publish_backend_docs(tag: str, sha: str, token: str) -> None:
    """Build the backend tag or verify a maintainer's build without a token."""
    project = 'kubeflow-pipelines'
    client = ReadTheDocsClient(token)
    if token:
        client.sync_versions(project)
        wait_for_version(client, project, tag)
        client.activate_version(project, tag)
        build_id = client.trigger_build(project, tag)
        build = wait_for_build(client, project, build_id)
    else:
        builds = client.request(
            'GET', f'/projects/{project}/versions/{tag}/builds/?limit=1'
        )
        build = next(iter(builds['results']), {})

    if (
        build.get('state', {}).get('code') != 'finished'
        or build.get('success') is not True
        or build.get('version') != tag
        or build.get('commit') != sha
    ):
        raise ReadTheDocsError(
            f'No successful {project} build for tag {tag} at {sha}.'
        )

    url = verify_tag_url(tag)
    print(f'Verified {url} at {sha} (Read the Docs build {build["id"]}).')


def verify_tag_url(tag: str) -> str:
    """Verify that the public tag URL serves docs without a redirect."""
    url = f'https://kubeflow-pipelines.readthedocs.io/en/{tag}/'
    request = urllib.request.Request(
        url,
        method='HEAD',
        headers={'User-Agent': 'kfpr (https://github.com/kubeflow/pipelines)'},
    )
    try:
        with urllib.request.urlopen(request, timeout=30) as response:
            if response.status != 200 or response.geturl() != url:
                raise ReadTheDocsError(f'Expected the tagged docs at {url}.')
    except urllib.error.URLError as error:
        raise ReadTheDocsError(f'Cannot open {url}: {error}') from error
    return url
