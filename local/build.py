#!/usr/bin/env python3
# Copyright 2026 The Kubeflow Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
"""Builds the kfp-standalone wheel for this machine.

The wheel carries the API server, compiled here with the Go toolchain,
and the UI, built here with Node.js. Run it from anywhere in a checkout:

python local/build.py                      # wheel in local/dist python
local/build.py --payload-only DIR   # payload only, for development

With --payload-only, run the result without installing a wheel:

pip install -e local -e sdk/python KFP_LOCAL_PAYLOAD_DIR=DIR kfp local
ui
"""

import argparse
import json
import os
import pathlib
import platform
import shutil
import subprocess
import sys
import tempfile

ROOT = pathlib.Path(__file__).resolve().parents[1]
LOCAL = ROOT / 'local'
FRONTEND = ROOT / 'frontend'
MIN_NODE_MAJOR = 24
# The oldest macOS the API server is built to run on, unless
# MACOSX_DEPLOYMENT_TARGET says otherwise.
MACOS_DEPLOYMENT_TARGET = '13.0'


def run(command: list, cwd: pathlib.Path, env: dict = None) -> None:
    where = cwd.relative_to(ROOT) if cwd.is_relative_to(ROOT) else cwd
    print(f'+ ({where}) {" ".join(map(str, command))}', flush=True)
    subprocess.run(command, cwd=cwd, env=env, check=True)


def output(command: list, cwd: pathlib.Path = ROOT) -> str:
    return subprocess.run(
        command, cwd=cwd, check=True, capture_output=True, text=True
    ).stdout.strip()


def require(tool: str, purpose: str) -> str:
    path = shutil.which(tool)
    if path is None:
        sys.exit(f'{tool} is required {purpose} but was not found on PATH.')
    return path


def build_api_server(payload: pathlib.Path) -> None:
    """Compiles the API server.

    SQLite makes it a cgo build, so it cannot be cross-compiled without
    a C toolchain for the target.
    """
    go = require('go', 'to compile the API server')
    target = payload / 'bin' / 'apiserver'
    target.parent.mkdir(parents=True)
    env = dict(os.environ, CGO_ENABLED='1')
    if sys.platform == 'darwin':
        # Otherwise the C parts target the macOS version of the build machine,
        # and the server runs nowhere older. The compiler flags carry the
        # target as well, because the Go build cache is keyed on them and not
        # on the environment variable: objects cached for another target
        # would be reused.
        macos = env.setdefault(
            'MACOSX_DEPLOYMENT_TARGET', MACOS_DEPLOYMENT_TARGET
        )
        minimum = f'-mmacosx-version-min={macos}'
        env['CGO_CFLAGS'] = f'{env.get("CGO_CFLAGS", "-O2 -g")} {minimum}'
        env['CGO_LDFLAGS'] = f'{env.get("CGO_LDFLAGS", "-O2 -g")} {minimum}'
    run(
        [
            go,
            'build',
            '-trimpath',
            '-ldflags=-s -w',
            '-o',
            target,
            './backend/src/apiserver',
        ],
        ROOT,
        env,
    )
    config = payload / 'config'
    config.mkdir()
    shutil.copy(ROOT / 'backend/src/apiserver/config/config.json', config)


def build_ui(payload: pathlib.Path, install: bool) -> None:
    """Builds the browser application and the Node.js server behind it."""
    npm = require('npm', 'to build the UI')
    if install or not (FRONTEND / 'node_modules').is_dir():
        # Also installs the server's dependencies, through postinstall.
        run([npm, 'ci'], FRONTEND)
    # "vite build" without the lint and type checks of "npm run build":
    # those belong to the frontend's own CI, not to packaging.
    run([npm, 'run', 'build:tailwind'], FRONTEND)
    run([npm, 'exec', '--', 'vite', 'build'], FRONTEND)
    shutil.copytree(FRONTEND / 'build', payload / 'ui' / 'client')

    # The server is built in a copy, so that pruning its development
    # dependencies does not touch the checkout.
    with tempfile.TemporaryDirectory() as scratch:
        server = pathlib.Path(scratch) / 'server'
        shutil.copytree(
            FRONTEND / 'server',
            server,
            ignore=shutil.ignore_patterns('node_modules', 'dist', 'coverage'),
        )
        shutil.copy(FRONTEND / '.npmrc', server)
        run([npm, 'ci'], server)
        run([npm, 'run', 'build'], server)
        run([npm, 'prune', '--omit=dev'], server)
        target = payload / 'ui' / 'server'
        target.mkdir(parents=True)
        shutil.copytree(server / 'dist', target / 'dist')
        shutil.copytree(
            server / 'node_modules', target / 'node_modules', symlinks=True
        )
        shutil.copy(server / 'package.json', target)


def wheel_platform_tag(api_server: pathlib.Path) -> str:
    """Returns the wheel platform tag for what the API server needs to run.

    The tag is read from the executable rather than from the Python that
    runs this script, whose own platform says nothing about the server.
    """
    machine = platform.machine().lower()
    if sys.platform == 'darwin':
        fields = output(['otool', '-l', str(api_server)]).split()
        if 'minos' not in fields:
            sys.exit(f'Cannot read the minimum macOS version of {api_server}.')
        major, minor = (fields[fields.index('minos') + 1].split('.') + ['0'])[
            :2
        ]
        # From macOS 11 on, installers only know tags with a minor version
        # of 0.
        return f'macosx_{major}_{minor if int(major) < 11 else 0}_{machine}'
    library, version = platform.libc_ver()
    if library == 'glibc' and version:
        # The server is linked against this machine's glibc and runs with
        # this version or a newer one.
        return f'manylinux_{version.replace(".", "_")}_{machine}'
    return f'linux_{machine}'


def write_manifest(payload: pathlib.Path) -> None:
    node = require('node', 'to build the UI')
    node_version = output([node, '--version']).lstrip('v')
    try:
        commit = output(['git', 'rev-parse', 'HEAD'])
    except (subprocess.CalledProcessError, FileNotFoundError):
        commit = 'unknown'
    manifest = {
        'platform': f'{platform.system().lower()}-{platform.machine().lower()}',
        'wheel_platform_tag': wheel_platform_tag(payload / 'bin' / 'apiserver'),
        # The oldest Node.js line the UI server is verified to run on. The
        # launcher refuses older ones; building needs the pinned version.
        'node_major': min(MIN_NODE_MAJOR, int(node_version.split('.')[0])),
        'node_version': node_version,
        'go_version': output([require('go', ''), 'env', 'GOVERSION']),
        'commit': commit,
    }
    (payload / 'manifest.json').write_text(
        json.dumps(manifest, indent=2) + '\n'
    )


def build_payload(payload: pathlib.Path, install: bool) -> None:
    if payload.exists() and any(payload.iterdir()):
        sys.exit(f'{payload} exists and is not empty; remove it first.')
    payload.mkdir(parents=True, exist_ok=True)
    build_api_server(payload)
    build_ui(payload, install)
    write_manifest(payload)


def build_wheel(payload: pathlib.Path, output_dir: pathlib.Path) -> None:
    uv = shutil.which('uv')
    command = (
        [uv, 'build', '--wheel', '--out-dir', output_dir, LOCAL]
        if uv
        else [
            sys.executable,
            '-m',
            'build',
            '--wheel',
            '--outdir',
            output_dir,
            LOCAL,
        ]
    )
    run(command, ROOT, dict(os.environ, KFP_LOCAL_BUILD_PAYLOAD=str(payload)))


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.split('\n')[0])
    parser.add_argument(
        '--output-dir',
        type=pathlib.Path,
        default=LOCAL / 'dist',
        help='Where to write the wheel.',
    )
    parser.add_argument(
        '--payload-only',
        type=pathlib.Path,
        metavar='DIR',
        help='Assemble the payload in DIR and build no wheel.',
    )
    parser.add_argument(
        '--skip-npm-install',
        action='store_true',
        help='Reuse frontend/node_modules instead of running "npm ci".',
    )
    args = parser.parse_args()

    if args.payload_only:
        build_payload(args.payload_only.resolve(), not args.skip_npm_install)
        print(f'Payload written to {args.payload_only.resolve()}')
        return
    with tempfile.TemporaryDirectory() as scratch:
        payload = pathlib.Path(scratch) / 'payload'
        build_payload(payload, not args.skip_npm_install)
        args.output_dir.mkdir(parents=True, exist_ok=True)
        build_wheel(payload, args.output_dir.resolve())
    print(f'Wheel written to {args.output_dir.resolve()}')


if __name__ == '__main__':
    main()
