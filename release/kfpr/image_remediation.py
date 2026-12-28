"""Generate reviewable updates from an existing first-party OSV JSON scan."""

import argparse
import json
import re
from pathlib import Path

from .osv_image_scan import validate_report
from .osv_reports import image_updates


def dockerfile_candidate(updates: list[dict]) -> str | None:
    """Only propose upgrades from the installed distribution's repositories."""
    debian = set()
    alpine = set()
    for update in updates:
        binary = update['binary']
        if not isinstance(binary, str) or not any(
            update['fixed_versions_by_advisory'].values()
        ):
            continue
        # Only accept literal package names. APT treats trailing + and -
        # as install and removal requests.
        if (
            update['target'] == '/var/lib/dpkg/status'
            and re.fullmatch(r'Debian:[0-9]+', update['ecosystem'])
            and re.fullmatch(r'[a-z0-9][a-z0-9.+-]*[a-z0-9]', binary)
        ):
            debian.add(binary)
        if (
            update['target'] == '/lib/apk/db/installed'
            and re.fullmatch(r'Alpine:v[0-9]+\.[0-9]+', update['ecosystem'])
            and re.fullmatch(r'[a-z0-9][a-z0-9._+-]*', binary)
        ):
            alpine.add(binary)
    if alpine and not debian:
        return 'RUN apk upgrade --no-cache ' + ' '.join(sorted(alpine))
    if not debian or alpine:
        return None
    return (
        'RUN apt-get update && apt-get install -y --no-install-recommends '
        '--no-remove --only-upgrade '
        + ' '.join(sorted(debian))
        + ' && rm -rf /var/lib/apt/lists/*'
    )


def generate(directory: Path) -> None:
    subject = directory / 'subject.json'
    if not subject.exists():
        subject = directory / 'lane.json'
    identity = json.loads(subject.read_text())
    scan = json.loads((directory / 'scan.json').read_text())
    validate_report(scan, identity['image_id'], 'json')
    updates = image_updates(scan['report'])
    plan = {
        'image_id': identity['image_id'],
        'platform': identity['platform'],
        'archive_sha256': scan['archive_sha256'],
        'packages': updates,
        'dockerfile_candidate': dockerfile_candidate(updates),
    }
    (directory / 'remediation.json').write_text(
        json.dumps(plan, indent=2) + '\n'
    )


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('directory', type=Path)
    generate(parser.parse_args().directory)
