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
"""Compare full OSV evidence for manifest image upgrades on Linux amd64."""

import argparse
import hashlib
import json
import re
import subprocess
from pathlib import Path

import yaml

TARGETS = {
    'profile-controller': (
        'manifests/kustomize/base/installs/multi-user/'
        'pipelines-profile-controller/deployment.yaml',
        'profile-controller',
    ),
    'seaweedfs': (
        'manifests/kustomize/third-party/seaweedfs/base/seaweedfs/'
        'seaweedfs-deployment.yaml',
        'seaweedfs',
    ),
    'argo-controller': (
        'manifests/kustomize/third-party/argo/base/'
        'workflow-controller-deployment-patch.yaml',
        'workflow-controller',
    ),
    'argo-executor': (
        'manifests/kustomize/third-party/argo/base/'
        'workflow-controller-deployment-patch.yaml',
        'workflow-controller',
    ),
}
PLATFORM = 'linux/amd64'


def image_reference(checkout: Path, target: str) -> str:
    """Read one named manifest container or Argo executor image reference."""
    relative, name = TARGETS[target]
    manifest = yaml.safe_load((checkout / relative).read_text())
    containers = manifest['spec']['template']['spec']['containers']
    matches = [item for item in containers if item['name'] == name]
    if len(matches) != 1:
        raise ValueError('Expected exactly one target container')
    container = matches[0]
    if target == 'argo-executor':
        args = container.get('args', [])
        values = [
            args[i + 1]
            for i, value in enumerate(args[:-1])
            if value == '--executor-image'
        ]
        values += [
            item['value']
            for item in container.get('env', [])
            if item.get('name') == 'ARGO_EXECUTOR_IMAGE'
        ]
        if len(values) != 1:
            raise ValueError('Expected exactly one executor image reference')
        reference = values[0]
    else:
        reference = container['image']
    if (
        not isinstance(reference, str)
        or not reference
        or reference.startswith('-')
    ):
        raise ValueError('Invalid image reference')
    return reference


def build_profile_image(
    checkout: Path, reference: str, sha: str
) -> dict | None:
    """Build the first-party profile runtime from this checkout, never its
    tag."""
    repository = reference.split('@', 1)[0].rsplit(':', 1)[0]
    if repository.rsplit('/', 1)[-1] != 'kfp-profile-controller':
        return None
    if not re.fullmatch(r'[0-9a-f]{40}', sha):
        raise ValueError('Invalid profile runtime source SHA')
    context = checkout / Path(TARGETS['profile-controller'][0]).parent
    files = ('Dockerfile', 'requirements.txt')
    hashes = {}
    for name in files:
        path = context / name
        content = path.read_bytes()
        tracked = subprocess.check_output(
            [
                'git',
                '-C',
                str(checkout),
                'show',
                f'{sha}:{path.relative_to(checkout).as_posix()}',
            ]
        )
        if content != tracked:
            raise ValueError(f'Profile runtime {name} differs from source SHA')
        hashes[name] = hashlib.sha256(content).hexdigest()
    local = f'kfp-profile-controller:compat-{sha}'
    subprocess.run(
        [
            'bash',
            str(
                checkout
                / '.github/resources/scripts/docker-buildx-build-with-retry.sh'
            ),
            '--load',
            '--platform',
            PLATFORM,
            '--tag',
            local,
            '--label',
            f'org.opencontainers.image.revision={sha}',
            '--file',
            str(context / 'Dockerfile'),
            str(context),
        ],
        check=True,
    )
    return {'source_sha': sha, 'image': local, 'recipe_sha256': hashes}


def compare_reports(baseline: dict, candidate: dict) -> dict:
    """Group transitive advisory aliases across both reports, not packages.

    Absence from the candidate scan is an observation, not an
    applicability determination or a release-gate exemption. Raw package
    occurrences remain.
    """
    from kfpr.osv_reports import findings

    rows = []
    unknown_fixability = []
    for side, report in [('baseline', baseline), ('candidate', candidate)]:
        entries = findings(report, comparison_only=True)
        rows.append(entries)
        missing = {
            (entry['id'], entry['package'], entry['missing_alpine_release'])
            for entry in entries
            if 'missing_alpine_release' in entry
        }
        for identifier, package, release in sorted(missing):
            unknown_fixability.append(
                {
                    'side': side,
                    'id': identifier,
                    'package': package,
                    'missing_alpine_release': release,
                }
            )
            # Escape scanner data before emitting a GitHub workflow command.
            detail = json.dumps([identifier, package, release]).replace(
                '%', '%25'
            )
            print(
                f'::warning::{side} OSV advisory lacks the scanned Alpine release '
                f'{detail}. Retained for comparison only. Fixability is unknown.'
            )
    parents = {}

    # Join aliases across both reports before comparing their connected groups.
    # An alias bridge introduced by either report must also join the other side.
    def root(value: str) -> str:
        parents.setdefault(value, value)
        while parents[value] != value:
            value = parents[value]
        return value

    for side in rows:
        for finding in side:
            ids = [finding['id'], *finding['aliases']]
            for identifier in ids[1:]:
                parents[root(identifier)] = root(ids[0])
            root(ids[0])
    groups = {}
    for identifier in parents:
        groups.setdefault(root(identifier), []).append(identifier)
    present = [{root(item['id']) for item in side} for side in rows]

    def aliases(identifiers):
        return sorted(sorted(groups[key]) for key in identifiers)

    return {
        'unknown_fixability': unknown_fixability,
        'baseline_occurrences': len(rows[0]),
        'candidate_occurrences': len(rows[1]),
        'baseline_advisory_groups': len(present[0]),
        'candidate_advisory_groups': len(present[1]),
        'absent_from_candidate': aliases(present[0] - present[1]),
        'new_in_candidate': aliases(present[1] - present[0]),
        'present_in_both': aliases(present[0] & present[1]),
    }


def capture(checkout: Path, target: str, output: Path) -> tuple[dict, dict]:
    """Scan the same immutable Linux AMD64 image in JSON and SARIF formats."""
    from kfpr.osv_image_scan import scan_image, validate_report

    output.mkdir(parents=True, exist_ok=True)
    reference = image_reference(checkout, target)
    sha = subprocess.check_output(
        ['git', '-C', str(checkout), 'rev-parse', 'HEAD'], text=True
    ).strip()
    build = (
        build_profile_image(checkout, reference, sha)
        if target == 'profile-controller'
        else None
    )
    resolved_reference = build['image'] if build else reference
    if not build:
        subprocess.run(
            ['docker', 'pull', '--platform', PLATFORM, reference], check=True
        )
    inspected = json.loads(
        subprocess.check_output(
            ['docker', 'image', 'inspect', resolved_reference], text=True
        )
    )
    if len(inspected) != 1:
        raise ValueError('Expected exactly one inspected image')
    metadata = inspected[0]
    image_id = metadata.get('Id', '')
    if not re.fullmatch(r'sha256:[0-9a-f]{64}', image_id):
        raise ValueError('Invalid immutable image ID')
    if (metadata.get('Os'), metadata.get('Architecture')) != ('linux', 'amd64'):
        raise ValueError('Image platform does not match Linux amd64')
    digests = metadata.get('RepoDigests', [])
    if build:
        if (
            metadata.get('Config', {})
            .get('Labels', {})
            .get('org.opencontainers.image.revision')
            != sha
        ):
            raise ValueError('Built profile image does not match source SHA')
    elif not isinstance(digests, list) or not digests:
        raise ValueError('Pulled image has no repository digest')
    subject = {
        'source_sha': sha,
        'manifest': TARGETS[target][0],
        'image': reference,
        'image_id': image_id,
        'repo_digests': digests,
        'platform': PLATFORM,
    }
    if build:
        subject['build'] = build
    (output / 'subject.json').write_text(json.dumps(subject, indent=2) + '\n')
    report = None
    for report_format in ('json', 'sarif'):
        directory = output / report_format
        directory.mkdir()
        scan_image(
            image_id,
            PLATFORM,
            directory,
            report_format=report_format,
            comparison_only=True,
        )
        envelope = json.loads((directory / 'scan.json').read_text())
        validate_report(envelope, image_id, report_format, comparison_only=True)
        if report_format == 'json':
            report = envelope['report']
    return subject, report


def main() -> None:
    """Capture baseline/candidate evidence and write their alias comparison."""
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--baseline', type=Path, required=True)
    parser.add_argument('--candidate', type=Path, required=True)
    parser.add_argument('--target', choices=TARGETS, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    before, old = capture(args.baseline, args.target, args.output / 'baseline')
    after, new = capture(args.candidate, args.target, args.output / 'candidate')
    comparison = {
        'schema': 1,
        'target': args.target,
        'platform': PLATFORM,
        'baseline': before,
        'candidate': after,
        'comparison': compare_reports(old, new),
    }
    (args.output / 'comparison.json').write_text(
        json.dumps(comparison, indent=2) + '\n'
    )
    print(json.dumps(comparison, indent=2))


if __name__ == '__main__':
    main()
