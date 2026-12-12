# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0
"""Detect sustained Kind storage stalls before starting nested pipeline tests."""

import json
import os
import subprocess
import time


def kubectl(*args):
    return subprocess.run(
        ['kubectl', '--request-timeout=10s', *args],
        capture_output=True,
        text=True,
        timeout=15,
        check=True,
    ).stdout


def slow_syncs(node, seconds):
    logs = kubectl(
        '-n', 'kube-system', 'logs', f'etcd-{node}', f'--since={seconds}s'
    )
    count = 0
    for line in logs.splitlines():
        if 'slow fdatasync' not in line:
            continue
        try:
            entry = json.loads(line)
        except json.JSONDecodeError:
            continue
        if isinstance(entry, dict) and entry.get('msg') == 'slow fdatasync':
            count += 1
    print(f'Kind etcd slow WAL syncs in the last {seconds}s: {count}')
    return count


def degraded(node):
    # Image imports can briefly saturate the disk. Only investigate a burst
    # that coincides with evidence of control-plane disruption.
    if slow_syncs(node, 90) < 3:
        return False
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
    restarts = {
        status['name']: status['restartCount']
        for pod in pods['items']
        for status in pod['status'].get('containerStatuses', [])
        if status['name'] in ('kube-scheduler', 'kube-controller-manager')
    }
    try:
        ready = kubectl('get', '--raw=/readyz').strip() == 'ok'
    except (subprocess.CalledProcessError, subprocess.TimeoutExpired):
        ready = False
    print(f'Kind API ready={ready}, control-plane restarts={restarts}')
    if ready and not any(restarts.values()):
        return False

    # Do not count the original image-load stalls again.
    time.sleep(30)
    return slow_syncs(node, 30) >= 2


def main():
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
