# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0
"""Detect sustained Kind storage stalls before nested tests."""

import datetime as dt
import json
import os
import subprocess
import time


def kubectl(*args: str) -> str:
    return subprocess.run(
        ['kubectl', '--request-timeout=10s', *args],
        capture_output=True,
        text=True,
        timeout=15,
        check=True,
    ).stdout


def slow_syncs(node: str, start: dt.datetime, end: dt.datetime) -> int:
    logs = kubectl(
        '-n',
        'kube-system',
        'logs',
        f'etcd-{node}',
        '--timestamps',
        f'--since-time={start.isoformat()}',
    )
    count = 0
    for line in logs.splitlines():
        if 'slow fdatasync' not in line:
            continue
        try:
            stamp, _, message = line.partition(' ')
            when = dt.datetime.fromisoformat(stamp.replace('Z', '+00:00'))
            if when.tzinfo is None or not start <= when < end:
                continue
            entry = json.loads(message)
        except ValueError:
            continue
        if isinstance(entry, dict) and entry.get('msg') == 'slow fdatasync':
            count += 1
    print(f'Kind etcd slow WAL syncs in [{start}, {end}): {count}')
    return count


def control_plane_restarts() -> dict[str, int]:
    pods = json.loads(
        kubectl(
            '-n',
            'kube-system',
            'get',
            'pods',
            '-l',
            'component in (kube-scheduler,kube-controller-manager)',
            '-o',
            'json',
        )
    )
    return {
        status['name']: status['restartCount']
        for pod in pods['items']
        for status in pod.get('status', {}).get('containerStatuses', [])
        if status['name'] in ('kube-scheduler', 'kube-controller-manager')
    }


def degraded(node: str) -> bool:
    # Image imports can briefly saturate the disk. Only investigate a burst
    # that coincides with evidence of control-plane disruption.
    end = dt.datetime.fromtimestamp(time.time(), dt.timezone.utc)
    if slow_syncs(node, end - dt.timedelta(seconds=90), end) < 3:
        return False
    try:
        restarts = control_plane_restarts()
    except (subprocess.SubprocessError, json.JSONDecodeError) as error:
        # Restart evidence is optional when the independent readiness probe fails.
        print(f'Kind restart counts unavailable ({type(error).__name__})')
        restarts = {}
    try:
        ready = kubectl('get', '--raw=/readyz').strip() == 'ok'
    except (subprocess.CalledProcessError, subprocess.TimeoutExpired):
        ready = False
    print(f'Kind API ready={ready}, control-plane restarts={restarts}')
    if ready and not any(restarts.values()):
        return False

    # Do not count the original image-load stalls again.
    start = dt.datetime.fromtimestamp(time.time(), dt.timezone.utc)
    time.sleep(30)
    return slow_syncs(node, start, start + dt.timedelta(seconds=30)) >= 2


def main() -> None:
    try:
        unhealthy = degraded(os.environ['CLUSTER_NAME'] + '-control-plane')
    except (subprocess.SubprocessError, json.JSONDecodeError) as error:
        # Inconclusive diagnostics never excuse deployment or test failures.
        print(
            f'::warning::Kind health check inconclusive ({type(error).__name__}). Continuing with deployment.'
        )
        return
    if not unhealthy:
        return
    if os.environ['HEALTH_MODE'] != 'initial':
        raise SystemExit(
            'Kind control plane still degraded on the replacement runner'
        )
    print(
        '::warning::Sustained etcd stalls and control-plane disruption. Moving this configuration to a fresh runner.'
    )
    with open(os.environ['GITHUB_OUTPUT'], 'a') as output:
        print('retry=true', file=output)


if __name__ == '__main__':
    main()
