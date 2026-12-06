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
"""Run-local image inventory, retry timing and missing-artifact evidence."""
import argparse
from datetime import datetime
import json
import os
from pathlib import Path
import subprocess
import sys
import time


def epoch(value):
    parsed = datetime.fromisoformat(value.replace('Z', '+00:00'))
    if parsed.tzinfo is None:
        raise ValueError('Artifact timestamp lacks a timezone')
    return int(parsed.timestamp())


def inventory(pages):
    """Require every page and a unique ID per row before inferring absence."""
    rows = []
    ids = set()
    total = None
    for page in pages:
        if isinstance(page, str):
            page = json.loads(page)
        count = page['total_count']
        if type(count) is not int or count < 0 or (total is not None and
                                                   total != count):
            raise ValueError('Inconsistent artifact inventory size')
        total = count
        if not isinstance(page['artifacts'], list):
            raise ValueError('Invalid artifact inventory')
        for item in page['artifacts']:
            if (type(item['id']) is not int or item['id'] <= 0 or
                    item['id'] in ids or not isinstance(item['name'], str) or
                    not item['name'] or type(item['expired']) is not bool):
                raise ValueError('Ambiguous artifact inventory')
            ids.add(item['id'])
            rows.append(item)
    if len(rows) != total:
        raise ValueError('Incomplete artifact inventory')
    return rows


def unavailable(rows, required):
    for name in required:
        matching = [item for item in rows if item['name'] == name]
        if not matching:
            return 'missing', name, None
        if all(item['expired'] for item in matching):
            return 'expired', name, max(item['id'] for item in matching)
    return None


def receipt(rows, required, run_id, attempt, now):
    if unavailable(rows, required):
        raise ValueError('Cannot certify an unavailable image artifact')
    live = [
        item for item in rows
        if item['name'] in required and not item['expired']
    ]
    return dict(
        run_id=run_id,
        run_attempt=attempt,
        verified_at=now,
        created_at=min(epoch(item['created_at']) for item in live),
        expires_at=min(epoch(item['expires_at']) for item in live))


def needs_check(previous, run_id, attempt, now):
    if not isinstance(previous, dict) or previous.get('run_id') != run_id:
        return True
    if not (type(previous.get('run_attempt')) is int and
            0 < previous['run_attempt'] <= attempt and all(
                type(previous.get(key)) is int
                for key in ['verified_at', 'created_at', 'expires_at']) and
            0 < previous['created_at'] <= previous['verified_at'] <= now):
        return True
    print(
        f"Run-local image retry: oldest artifact age {now - previous['created_at']}s; "
        f"readiness verified {now - previous['verified_at']}s ago on attempt {previous['run_attempt']}."
    )
    return now >= previous['expires_at']


def inspect_live(run_id):
    # A failed request, partial inventory, or malformed data supplies no
    # evidence. Never interpret a GitHub 403/429 as an expired image.
    repo = os.environ['GITHUB_REPOSITORY']
    result = subprocess.run([
        'gh', 'api', '--paginate', '--slurp',
        f'repos/{repo}/actions/runs/{run_id}/artifacts?per_page=100'
    ],
                            check=True,
                            stdout=subprocess.PIPE,
                            text=True)
    return inventory(json.loads(result.stdout))


def report(rows, required, run_id, attempt):
    loss = unavailable(rows, required)
    if not loss:
        return False
    reason, name, artifact_id = loss
    evidence = dict(
        version=1,
        reason=reason,
        run_id=run_id,
        run_attempt=attempt,
        artifact_name=name,
        artifact_id=artifact_id)
    print(
        '::error file=.github/workflows/image-builds.yml,title=KFP run-local image artifact unavailable::'
        + json.dumps(evidence, separators=(',', ':')))
    return True


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        'mode',
        choices=['available', 'ready', 'diagnose', 'preflight', 'download'])
    parser.add_argument('required', nargs='+')
    args = parser.parse_args()
    run_id = int(os.environ['GITHUB_RUN_ID'])
    attempt = int(os.environ['GITHUB_RUN_ATTEMPT'])
    now = int(time.time())
    if args.mode in ('available', 'ready', 'diagnose'):
        rows = inventory(sys.stdin)
        if args.mode == 'available':
            for name in args.required:
                if not unavailable(rows, [name]):
                    print(name)
        elif args.mode == 'ready':
            print('receipt=' + json.dumps(
                receipt(rows, args.required, run_id, attempt, now),
                separators=(',', ':')))
        else:
            return int(report(rows, args.required, run_id, attempt))
        return 0
    if args.mode == 'preflight':
        try:
            previous = json.loads(
                os.environ.get('IMAGE_ARTIFACT_RECEIPT') or 'null')
        except ValueError:
            previous = None
        if not needs_check(previous, run_id, attempt, now):
            return 0
        try:
            rows = inspect_live(run_id)
        except (subprocess.CalledProcessError, OSError, KeyError, ValueError,
                TypeError):
            # This optimization must not make healthy downloads depend on REST
            # quota. The normal download and file validation still run.
            print(
                '::warning::Retry preflight inventory unavailable; continuing to the artifact download.'
            )
            return 0
        return int(report(rows, args.required, run_id, attempt))
    # Wildcard downloads can omit an artifact; a transport error can also
    # leave partial files. Only live server evidence classifies producer loss.
    directory = Path(os.environ['IMAGE_DIRECTORY'])
    missing = [
        name for name in args.required
        if name != 'runtime-base-images' and not (directory / name /
                                                  f'{name}.tar').is_file()
    ]
    if not missing:
        return 0
    if not report(inspect_live(run_id), missing, run_id, attempt):
        print(
            'Download incomplete while the required run artifacts are available.',
            file=sys.stderr)
    return 1


if __name__ == '__main__':
    sys.exit(main())
