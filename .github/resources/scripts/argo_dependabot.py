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
"""Complete one stable Argo Dependabot update from trusted base files."""

import base64
import json
import os
import re
import subprocess
import time
from pathlib import Path
from typing import Literal, Protocol, overload

REPO = 'kubeflow/pipelines'
SCRIPTS = Path('.github/resources/scripts')
ARGO = Path('manifests/kustomize/third-party/argo')
DEPLOYMENT = str(ARGO / 'base/workflow-controller-deployment-patch.yaml')
VERSION = Path('third_party/argo/VERSION')
TAG = r'v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)'
COMMIT = """
mutation($input: CreateCommitOnBranchInput!) {
  createCommitOnBranch(input: $input) { commit { oid } }
}
"""


def run(*args: str) -> str:
    return subprocess.check_output(args, text=True).strip()


def eligible(pr: dict, branch: str, base: str) -> bool:
    head = pr['head']
    return (
        pr['state'] == 'open'
        and pr['draft'] is False
        and pr['user']['login'] == 'dependabot[bot]'
        and pr['base']['ref'] == branch
        and pr['base']['sha'] == base
        and (head['repo'] or {}).get('full_name') == REPO
        and head['ref'].startswith(
            ('dependabot/docker/', 'dependabot/go_modules/')
        )
        and 'argo' in head['ref']
        and not any(
            label['name'].startswith(
                ('do-not-merge', 'needs-ok-to-test', 'hold')
            )
            for label in pr['labels']
        )
    )


def candidate(compare: dict, current: str) -> str | None:
    """Select one verified stable update within the current major."""
    if compare['ahead_by'] != 1 or len(compare['commits']) != 1:
        return None
    commit = compare['commits'][0]
    if (commit['author'] or {}).get('login') != 'dependabot[bot]' or not commit[
        'commit'
    ]['verification']['verified']:
        return None
    files = {f['filename']: f for f in compare['files']}
    if set(files) == {DEPLOYMENT}:
        change = files[DEPLOYMENT]
        pattern = r'quay\.io/argoproj/(?:workflow-controller|argoexec):'
    elif 'go.mod' in files and set(files) <= {'go.mod', 'go.sum'}:
        change = files['go.mod']
        pattern = r'github\.com/argoproj/argo-workflows/v[0-9]+ '
    else:
        return None
    if any(f['status'] != 'modified' for f in files.values()):
        return None
    added = [
        line
        for line in change.get('patch', '').splitlines()
        if line.startswith('+')
    ]
    tags = set(re.findall(pattern + '(' + TAG + r')(?=\s|$)', '\n'.join(added)))
    if len(tags) != 1:
        return None
    target = tags.pop()
    old, new = [tuple(map(int, t[1:].split('.'))) for t in (current, target)]
    if old[0] != new[0] or new <= old:
        return None
    return target


def additions(
    tree: dict, target: str, current: str, files: set[str]
) -> list[dict]:
    """Allow only the proposed tag to differ from the base."""
    if tree['truncated']:
        raise ValueError('Incomplete PR tree')
    entries = {f['path']: f for f in tree['tree']}
    paths = run('git', 'diff', '--name-only', 'HEAD').splitlines()
    allowed = {
        'README.md',
        'go.mod',
        'go.sum',
        str(VERSION),
        'third_party/argo/UPGRADE.md',
        '.github/resources/runtime-base-images.txt',
        DEPLOYMENT,
        str(ARGO / 'base/workflow-controller-configmap-patch.yaml'),
        *(
            str(ARGO / directory / 'kustomization.yaml')
            for directory in (
                'base',
                'installs/namespace',
                'installs/namespace/cluster-scoped',
                'installs/cluster',
            )
        ),
    }
    if not files <= set(paths) <= allowed or str(VERSION) not in paths:
        raise ValueError('Unexpected file set in synchronized update')
    changes = []
    for path in paths:
        entry = entries[path]
        if entry['mode'] != '100644':
            raise ValueError(f'Unexpected file mode: {path}')
        if entry['sha'] == run('git', 'hash-object', path):
            continue
        if entry['sha'] != run('git', 'rev-parse', f'HEAD:{path}'):
            if path not in (DEPLOYMENT, 'go.mod'):
                raise ValueError(f'Conflicting change in {path}')
            original = subprocess.check_output(['git', 'show', f'HEAD:{path}'])
            # Dependabot may update either image independently.
            prefixes = (
                (
                    'quay.io/argoproj/workflow-controller:',
                    'quay.io/argoproj/argoexec:',
                )
                if path == DEPLOYMENT
                else (
                    f'github.com/argoproj/argo-workflows/{current.split(".")[0]} ',
                )
            )
            for prefix in prefixes:
                proposed = original.replace(
                    (prefix + current).encode(), (prefix + target).encode()
                )
                if proposed == original:
                    continue
                expected = (
                    subprocess.check_output(
                        ['git', 'hash-object', '--stdin'], input=proposed
                    )
                    .decode()
                    .strip()
                )
                if entry['sha'] == expected:
                    break
            else:
                raise ValueError(f'Unexpected Dependabot edit in {path}')
        changes.append(
            {
                'path': path,
                'contents': base64.b64encode(Path(path).read_bytes()).decode(),
            }
        )
    return changes


class GitHubAPI(Protocol):
    @overload
    def __call__(
        self, path: str, *, pages: Literal[True]
    ) -> list[list[dict]]: ...

    @overload
    def __call__(
        self,
        path: str,
        *,
        pages: Literal[False] = False,
        data: dict | None = None,
    ) -> dict: ...


def coordinate(branch: str, api: GitHubAPI) -> None:
    base = run('git', 'rev-parse', 'HEAD')
    current = VERSION.read_text().strip()
    if '--github-output' not in (SCRIPTS / 'sync_argo_versions.py').read_text():
        print('Waiting for dynamic Argo pins on', branch)
        return

    proposals = []
    for page in api(f'pulls?state=open&base={branch}&per_page=100', pages=True):
        for pr in page:
            if not eligible(pr, branch, base):
                continue
            head = pr['head']['sha']
            comparison = api(f'compare/{base}...{head}')
            if any(f['filename'] == str(VERSION) for f in comparison['files']):
                print('A coordinated update is already open for', branch)
                return
            target = candidate(comparison, current)
            if target:
                proposals.append(
                    (pr, target, {f['filename'] for f in comparison['files']})
                )
    if not proposals:
        print('No eligible Dependabot Argo proposal for', branch)
        return
    if len({target for _, target, _ in proposals}) != 1:
        raise ValueError('Conflicting Argo proposals require maintainer review')
    # Prefer the image proposal when both ecosystems request the same release.
    pr, target, files = min(
        proposals, key=lambda item: DEPLOYMENT not in item[2]
    )
    number, head = pr['number'], pr['head']
    print(f'Checking #{number} on {branch}: {current} -> {target}')
    run('make', '-C', 'third_party/argo', 'update', f'ARGO_VERSION={target}')
    run(
        'python3',
        str(SCRIPTS / 'sync_argo_versions.py'),
        '--scope',
        'all',
        '--check',
    )
    run('git', 'diff', '--check')
    run(
        'python3',
        '-m',
        'unittest',
        'discover',
        '-s',
        str(SCRIPTS),
        '-p',
        '*argo*test.py',
    )
    changes = additions(
        api(f'git/trees/{head["sha"]}?recursive=1'), target, current, files
    )
    latest = api(f'pulls/{number}')
    if not eligible(latest, branch, base) or any(
        latest['head'][k] != head[k] for k in ('sha', 'ref')
    ):
        raise ValueError('PR changed while preparing the update')
    identity = (
        run('git', 'config', 'user.name')
        + ' <'
        + run('git', 'config', 'user.email')
        + '>'
    )
    result = api(
        'graphql',
        data={
            'query': COMMIT,
            'variables': {
                'input': {
                    'branch': {
                        'repositoryNameWithOwner': REPO,
                        'branchName': head['ref'],
                    },
                    'expectedHeadOid': head['sha'],
                    'message': {
                        'headline': f'chore(deps): synchronize Argo Workflows {target}',
                        'body': 'Signed-off-by: ' + identity,
                    },
                    'fileChanges': {'additions': changes},
                }
            },
        },
    )
    sha = result['data']['createCommitOnBranch']['commit']['oid']
    if api(f'pulls/{number}')['head']['sha'] != sha:
        raise ValueError('The synchronized commit is no longer the PR head')
    print(f'Updated #{number} at {sha}. Tide still requires native PR CI.')
    for attempt in range(6):
        if attempt:
            time.sleep(10)
        runs = api(
            f'actions/runs?event=pull_request&head_sha={sha}&per_page=100'
        )['workflow_runs']
        if any(r['conclusion'] == 'action_required' for r in runs):
            print(
                f'::warning::Approve workflows to run on PR #{number} at {sha}.'
            )
            return
        required = {
            '.github/workflows/api-server-tests.yml',
            '.github/workflows/e2e-test.yml',
        }
        if required <= {
            r['path']
            for r in runs
            if r['head_sha'] == sha and r['event'] == 'pull_request'
        }:
            return
    print(
        f'::warning::API and E2E workflows have not both registered for #{number} at {sha}. Check GitHub workflow approval.'
    )


def main() -> None:
    token = os.environ.pop('GH_TOKEN')

    @overload
    def api(path: str, *, pages: Literal[True]) -> list[list[dict]]: ...

    @overload
    def api(
        path: str, *, pages: Literal[False] = False, data: dict | None = None
    ) -> dict: ...

    def api(
        path: str, *, pages: bool = False, data: dict | None = None
    ) -> dict | list[list[dict]]:
        args = ['gh', 'api']
        if pages:
            args.extend(['--paginate', '--slurp'])
        if data:
            args.extend(['--input', '-'])
        args.append('graphql' if path == 'graphql' else f'repos/{REPO}/{path}')
        return json.loads(
            subprocess.check_output(
                args,
                input=json.dumps(data) if data else None,
                text=True,
                env=dict(os.environ, GH_TOKEN=token),
            )
        )

    coordinate(os.environ['BASE_BRANCH'], api)


if __name__ == '__main__':
    main()
