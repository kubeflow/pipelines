#!/usr/bin/env python3
"""Check the README matrix and upgrade guide against the same pins CI reads."""

import subprocess
import sys
from pathlib import Path

if __name__ == '__main__':
    updater = (
        Path(__file__).resolve().parents[1]
        / 'resources/scripts/sync_argo_versions.py'
    )
    sys.exit(
        subprocess.call(
            [sys.executable, str(updater), '--scope', 'docs', '--check']
        )
    )
