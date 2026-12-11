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
"""Retry exact digest resolution failures just after a GHCR push."""

import re
import subprocess
import sys
import time
from collections.abc import Collection, Sequence


def retry_digest_lookup(
    command: Sequence[str],
    reference: str,
    missing_errors: Collection[str],
    *,
    stdout: int | None = None,
) -> subprocess.CompletedProcess[str]:
    retryable = re.fullmatch(r'ghcr\.io/[^@\s]+@sha256:[0-9a-f]{64}', reference)
    delays = [1, 2, 4]
    while True:
        result = subprocess.run(
            command, stdout=stdout, stderr=subprocess.PIPE, text=True
        )
        sys.stderr.write(result.stderr)
        if not (
            delays
            and result.returncode
            and retryable
            and result.stderr.strip() in missing_errors
        ):
            return result
        delay = delays.pop(0)
        print(
            f'Retrying GHCR digest lookup in {delay}s: {reference}',
            file=sys.stderr,
        )
        time.sleep(delay)


def main() -> None:
    platform, reference = sys.argv[1:]
    result = retry_digest_lookup(
        ['docker', 'pull', '--platform', platform, reference],
        reference,
        (
            'Error response from daemon: manifest unknown',
            f'Error response from daemon: failed to resolve reference '
            f'"{reference}": {reference}: not found',
        ),
    )
    sys.exit(result.returncode)


if __name__ == '__main__':
    main()
