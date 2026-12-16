# Copyright 2026 The Kubeflow Authors
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
# http://www.apache.org/licenses/LICENSE-2.0
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
"""Emit bounded failure observations without copying test output into
notices."""

import argparse
import json
import os
import re
import xml.etree.ElementTree as ET
from pathlib import Path

MAX_BYTES = 16 * 1024 * 1024

# Ginkgo's JUnit timeline prints report headers at column zero and indents
# their contents. Both of these hooks collect logs shared by parallel specs.
SHARED_ENTRY = re.compile(
    r'^(?:Pod Log|Workflow Controller Logs) - .*?(?=^\S|\Z)',
    re.MULTILINE | re.DOTALL,
)


def signals(text: str, suite: str) -> set[str]:
    found = set()
    if (
        'git clone' in text
        and 'fatal: early EOF' in text
        and 'unexpected disconnect' in text
    ):
        found.add('git_transport_early_eof')
    if suite == 'mlflow' and re.search(
        r'pipeline_upload_server\.go:\d+\].*The name mlflow-e2e-[\w-]+ already exists',
        text,
    ):
        found.add('mlflow_fixture_collision')
    if 'Temporary failure in name resolution' in text:
        found.add('dns_temporary_failure')
    if re.search(
        r'(?:rpc error|failed to pull|Failed to pull).*\b(?:429|503)\b', text
    ):
        found.add('image_service_unavailable')
    return found


def evidence(suite: str, directory: Path, log: Path | None) -> dict:
    pattern = 'sdk-regression*.xml' if suite == 'sdk' else 'junit.xml'
    failures = 0
    matched = 0
    junit_complete = True
    direct = set()
    ambient = set()
    for path in directory.glob(pattern):
        try:
            with path.open('rb') as stream:
                report = stream.read(MAX_BYTES + 1)
            if len(report) > MAX_BYTES:
                junit_complete = False
                continue
            for case in ET.fromstring(report).iter('testcase'):
                errors = case.findall('failure') + case.findall('error')
                if not errors:
                    continue
                failures += 1
                codes = signals(
                    '\n'.join(
                        (error.text or '') + '\n' + error.get('message', '')
                        for error in errors
                    ),
                    suite,
                )
                for transcript in case.findall('system-err'):
                    text = transcript.text or ''
                    start = 0
                    for entry in SHARED_ENTRY.finditer(text):
                        codes.update(
                            signals(text[start : entry.start()], suite)
                        )
                        ambient.update(signals(entry.group(), suite))
                        start = entry.end()
                    codes.update(signals(text[start:], suite))
                direct.update(codes)
                matched += bool(codes)
        except (ET.ParseError, OSError):
            junit_complete = False
    junit_complete = junit_complete and failures > 0

    # Pod logs span multiple specs. Keep these clues separate from signals
    # found in the failing test itself, even if only one test failed.
    logs = [log] if log is not None else []
    if suite == 'sdk' and log is None:
        logs = list(directory.glob('sdk-regression*.log'))
    logs_complete = bool(logs)
    for path in logs:
        try:
            with path.open('rb') as stream:
                data = stream.read(MAX_BYTES + 1)
            if len(data) > MAX_BYTES:
                logs_complete = False
            # Git reports a single transport failure across multiple lines.
            ambient.update(
                signals(data[:MAX_BYTES].decode(errors='replace'), suite)
            )
        except OSError:
            logs_complete = False
    return {
        'version': 1,
        'sha': os.environ['GITHUB_SHA'],
        'run': int(os.environ['GITHUB_RUN_ID']),
        'attempt': int(os.environ['GITHUB_RUN_ATTEMPT']),
        'suite': suite,
        'failed': failures,
        'matched': matched,
        'junit_complete': junit_complete,
        'logs_complete': logs_complete,
        'complete': junit_complete and logs_complete,
        'direct': sorted(direct),
        'ambient': sorted(ambient),
    }


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        'suite', choices=['api', 'compiler', 'sdk', 'mlflow', 'e2e']
    )
    parser.add_argument('directory', type=Path)
    parser.add_argument(
        '--log', type=Path, help='Shared log path. Overrides SDK log discovery.'
    )
    args = parser.parse_args()
    record = evidence(args.suite, args.directory, args.log)
    print(
        '::notice::KFP_FAILURE_V1 ' + json.dumps(record, separators=(',', ':'))
    )
