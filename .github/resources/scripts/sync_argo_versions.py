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
"""Synchronize the declared Argo runtime, module, CI, and documentation
pins."""

import argparse
import os
import re
import subprocess
import sys
import tempfile
from pathlib import Path
from typing import Dict, List, Optional, Tuple

SEMVER_PATTERN = re.compile(
    r'v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)'
)
MODULE_PATTERN = re.compile(
    r'(?m)^[ \t]*(?:require[ \t]+)?(github\.com/argoproj/argo-workflows/v(\d+))[ \t]+'
    r'(v\d+\.\d+\.\d+)(?:[ \t]+//[^\n]*)?[ \t]*$'
)
VERSION_PATH = Path('third_party/argo/VERSION')
PRELOAD_PATH = Path('.github/resources/runtime-base-images.txt')
COMPATIBILITY_PATH = Path('third_party/argo/COMPATIBILITY_VERSION')
MANIFEST_ROOT = Path('manifests/kustomize/third-party/argo')
MANIFEST_REFS = (
    (MANIFEST_ROOT / 'base/kustomization.yaml', 1),
    (MANIFEST_ROOT / 'installs/namespace/kustomization.yaml', 1),
    (MANIFEST_ROOT / 'installs/namespace/cluster-scoped/kustomization.yaml', 1),
    (MANIFEST_ROOT / 'installs/cluster/kustomization.yaml', 2),
)


def _version_key(version: str) -> Tuple[int, int, int]:
    return tuple(int(part) for part in version[1:].split('.'))


def _validate_version(version: str) -> str:
    if SEMVER_PATTERN.fullmatch(version) is None:
        raise ValueError(
            f'expected an exact stable Argo version vX.Y.Z, found {version!r}'
        )
    return version


def _read_version(path: Path) -> str:
    return _validate_version(path.read_text(encoding='utf-8').strip())


def _runtime_versions(
    repo_root: Path, version: Optional[str] = None
) -> Tuple[str, str]:
    current = (
        _read_version(repo_root / VERSION_PATH)
        if version is None
        else _validate_version(version)
    )
    retained = _read_version(repo_root / COMPATIBILITY_PATH)
    if _version_key(retained)[0] != _version_key(current)[0]:
        raise ValueError(
            'COMPATIBILITY_VERSION and VERSION must share a major release'
        )
    if _version_key(retained)[:2] >= _version_key(current)[:2]:
        raise ValueError(
            'COMPATIBILITY_VERSION must select an older minor release than VERSION: '
            f'{retained} and {current}'
        )
    if _version_key(retained)[1] + 1 != _version_key(current)[1]:
        raise ValueError(
            'Set COMPATIBILITY_VERSION to a patch of the preceding minor '
            f'before upgrading to {current}'
        )
    return retained, current


def synchronized_contents(
    repo_root: Path, version: Optional[str] = None
) -> Dict[Path, str]:
    retained, current = _runtime_versions(repo_root, version)
    path = repo_root / PRELOAD_PATH
    contents = path.read_text(encoding='utf-8')
    images = (
        'quay.io/argoproj/workflow-controller',
        'quay.io/argoproj/argoexec',
    )
    entries = [
        line.strip()
        for line in contents.splitlines()
        if re.match(
            r'quay\.io/argoproj/(?:workflow-controller|argoexec)(?:[:@]|$)',
            line.strip(),
        )
    ]
    tags = {entry.partition(':')[2] for entry in entries}
    if (
        len(tags) != 2
        or any(not SEMVER_PATTERN.fullmatch(tag) for tag in tags)
        or sorted(entries)
        != sorted(f'{image}:{tag}' for image in images for tag in tags)
    ):
        raise ValueError(
            'runtime-base-images.txt must contain exactly the current and '
            'compatibility controller and executor images with stable tags'
        )
    # Replace only the two Argo image pairs, leaving other images on the same tag alone.
    older, newer = sorted(tags, key=_version_key)
    replacements = {
        f'{image}:{old}': f'{image}:{new}'
        for image in images
        for old, new in ((older, retained), (newer, current))
    }
    lines = contents.splitlines(keepends=True)
    for index, line in enumerate(lines):
        entry = line.strip()
        if entry in replacements:
            lines[index] = line.replace(entry, replacements[entry])
    return {path: ''.join(lines)}


def _replace_pin(
    contents: str,
    prefix: str,
    version: str,
    path: Path,
    expected_count: int = 1,
) -> str:
    pattern = re.compile(
        f'({prefix})v\\d+\\.\\d+\\.\\d+' + r"""(?=$|[\s\"'/&#])"""
    )
    updated, count = pattern.subn(
        lambda match: match.group(1) + version, contents
    )
    if count != expected_count:
        raise ValueError(
            f'{path}: expected {expected_count} Argo version references, found {count}'
        )
    return updated


def _module_metadata(contents: str) -> Tuple[str, str]:
    matches = list(MODULE_PATTERN.finditer(contents))
    if len(matches) != 1:
        raise ValueError(
            'go.mod must contain exactly one stable Argo module requirement'
        )
    match = matches[0]
    version = _validate_version(match.group(3))
    if int(match.group(2)) != _version_key(version)[0]:
        raise ValueError(
            'Argo module path and version must have the same major version'
        )
    return match.group(1), version


def _module_contents(contents: str, version: str) -> str:
    module, current = _module_metadata(contents)
    if _version_key(current)[0] != _version_key(version)[0]:
        raise ValueError(
            f'Argo major upgrades require a code migration: {current} -> {version}'
        )
    match = MODULE_PATTERN.search(contents)
    return contents[: match.start(3)] + version + contents[match.end(3) :]


def _has_module_sums(contents: str, module: str, version: str) -> bool:
    return all(
        re.search(
            rf'(?m)^{re.escape(module)} {re.escape(version + suffix)} h1:\S+$',
            contents,
        )
        for suffix in ('', '/go.mod')
    )


def _tidied_module(
    repo_root: Path, expected_mod: str, version: str
) -> Dict[Path, str]:
    # An alternate manifest keeps failed Go resolution from changing tracked
    # files, while running at the repository root preserves local replacements.
    with tempfile.NamedTemporaryFile(
        mode='w',
        suffix='.mod',
        prefix='.argo-update-',
        dir=repo_root,
        encoding='utf-8',
        delete=False,
    ) as handle:
        handle.write(expected_mod)
        mod_path = Path(handle.name)
    sum_path = mod_path.with_suffix('.sum')
    try:
        sum_path.write_text(
            (repo_root / 'go.sum').read_text(encoding='utf-8'), encoding='utf-8'
        )
        environment = dict(os.environ, GOWORK='off', GOTOOLCHAIN='local')
        subprocess.run(
            ['go', 'mod', 'tidy', f'-modfile={mod_path}'],
            cwd=repo_root,
            env=environment,
            check=True,
            capture_output=True,
            text=True,
        )
        updated_mod = mod_path.read_text(encoding='utf-8')
        module, resolved_version = _module_metadata(updated_mod)
        if resolved_version != version:
            raise ValueError(
                f'Go resolved Argo {resolved_version}, expected {version}'
            )
        compiler = re.compile(r'(?m)^(?:go|toolchain)\s+[^\n]+$')
        if compiler.findall(updated_mod) != compiler.findall(expected_mod):
            raise ValueError(
                'Argo update changes the Go compiler; update Go separately first'
            )
        updated_sum = sum_path.read_text(encoding='utf-8')
        if not _has_module_sums(updated_sum, module, version):
            raise ValueError(
                f'Go resolution did not produce checksums for {module}@{version}'
            )
        return {
            repo_root / 'go.mod': updated_mod,
            repo_root / 'go.sum': updated_sum,
        }
    finally:
        mod_path.unlink(missing_ok=True)
        sum_path.unlink(missing_ok=True)


def _updated_readme(repo_root: Path, target: str) -> str:
    retained, target = _runtime_versions(repo_root, target)
    older = retained.rsplit('.', 1)[0]
    newer = target.rsplit('.', 1)[0]
    readme = (repo_root / 'README.md').read_text(encoding='utf-8')
    readme, count = re.subn(
        r'(?m)^([ \t]*\|[ \t]*Argo Workflows[ \t]*\|[ \t]*)'
        r'v[0-9]+\.[0-9]+([ \t]*,[ \t]*)v[0-9]+\.[0-9]+([ \t]*\|[ \t]*)$',
        rf'\g<1>{older}\g<2>{newer}\g<3>',
        readme,
    )
    if count != 1:
        raise ValueError(
            'README.md must contain one Argo Workflows compatibility row'
        )
    readme, count = re.subn(
        r'This branch supports Argo Workflows \d+\.\d+\.x and \d+\.\d+\.x,\n'
        r'> tested at \d+\.\d+\.\d+ and \d+\.\d+\.\d+ respectively\.',
        f'This branch supports Argo Workflows {older[1:]}.x and {newer[1:]}.x,\n'
        f'> tested at {retained[1:]} and {target[1:]} respectively.',
        readme,
    )
    if count != 1:
        raise ValueError(
            'README.md must contain one Argo Workflows compatibility notice'
        )
    return readme


def planned_contents(
    repo_root: Path, scope: str, version: Optional[str] = None
) -> Dict[Path, str]:
    if scope not in ('all', 'ci', 'manifests', 'backend', 'docs'):
        raise ValueError(f'unknown update scope: {scope}')
    if version is not None and scope != 'all':
        raise ValueError('--version requires --scope all')
    current = _read_version(repo_root / VERSION_PATH)
    target = _validate_version(version) if version is not None else current
    if _version_key(current)[0] != _version_key(target)[0]:
        raise ValueError(
            f'Argo major upgrades require a code migration: {current} -> {target}'
        )
    planned = (
        synchronized_contents(repo_root, target)
        if scope in ('all', 'ci')
        else {}
    )
    if scope == 'ci':
        return planned
    if scope == 'all':
        planned[repo_root / VERSION_PATH] = target + '\n'
    if scope in ('all', 'backend'):
        module_path = repo_root / 'go.mod'
        planned[module_path] = _module_contents(
            module_path.read_text(encoding='utf-8'), target
        )
    if scope in ('all', 'manifests'):
        pins = [
            (
                p,
                r'https://github\.com/argoproj/argo-workflows/[^\s?]+\?ref=',
                count,
            )
            for p, count in MANIFEST_REFS
        ]
        deployment = (
            MANIFEST_ROOT / 'base/workflow-controller-deployment-patch.yaml'
        )
        pins += [
            (deployment, r'quay\.io/argoproj/workflow-controller:', 1),
            (deployment, r'quay\.io/argoproj/argoexec:', 1),
            (
                MANIFEST_ROOT / 'base/workflow-controller-configmap-patch.yaml',
                r'https://github\.com/argoproj/argo-workflows/blob/',
                3,
            ),
        ]
        for relative_path, prefix, count in pins:
            path = repo_root / relative_path
            contents = (
                planned[path]
                if path in planned
                else path.read_text(encoding='utf-8')
            )
            planned[path] = _replace_pin(
                contents, prefix, target, relative_path, count
            )
    if scope in ('all', 'docs'):
        planned[repo_root / 'README.md'] = _updated_readme(repo_root, target)
        path = repo_root / 'third_party/argo/UPGRADE.md'
        planned[path] = _replace_pin(
            path.read_text(encoding='utf-8'), 'ARGO_TAG=', target, path
        )
    return planned


def sync(
    repo_root: Path,
    check: bool = False,
    scope: str = 'ci',
    version: Optional[str] = None,
) -> List[Path]:
    planned = planned_contents(repo_root, scope, version)
    missing_sums = []
    if scope in ('all', 'backend'):
        module_path = repo_root / 'go.mod'
        module, target = _module_metadata(planned[module_path])
        if check:
            sum_path = repo_root / 'go.sum'
            if not _has_module_sums(
                sum_path.read_text(encoding='utf-8'), module, target
            ):
                missing_sums.append(sum_path)
        else:
            planned.update(
                _tidied_module(repo_root, planned[module_path], target)
            )
    changed_paths = [
        path
        for path, contents in planned.items()
        if path.read_text(encoding='utf-8') != contents
    ]
    if not check:
        for path in changed_paths:
            path.write_text(planned[path], encoding='utf-8')
    return changed_paths + missing_sums


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument('--check', action='store_true')
    parser.add_argument(
        '--scope',
        choices=('ci', 'all', 'manifests', 'backend', 'docs'),
        default='ci',
    )
    parser.add_argument('--version')
    parser.add_argument(
        '--github-output',
        action='store_true',
        help='Print validated runtime pins for GitHub Actions without editing files',
    )
    args = parser.parse_args()
    repo_root = Path(__file__).resolve().parents[3]
    try:
        if args.github_output:
            if args.check or args.version is not None or args.scope != 'ci':
                parser.error('--github-output reads the checked-in pins only')
            retained, current = _runtime_versions(repo_root)
            print(f'argo_version={current}')
            print(f'argo_compatibility_version={retained}')
            return 0
        changed_paths = sync(
            repo_root, check=args.check, scope=args.scope, version=args.version
        )
    except subprocess.CalledProcessError as error:
        print(
            f'Argo update failed: {error.stderr.strip() or error}',
            file=sys.stderr,
        )
        return 1
    except (OSError, ValueError) as error:
        print(f'Argo update failed: {error}', file=sys.stderr)
        return 1
    if args.check and changed_paths:
        for path in changed_paths:
            print(
                f'Argo version reference is out of date: {path.relative_to(repo_root)}'
            )
        return 1
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
