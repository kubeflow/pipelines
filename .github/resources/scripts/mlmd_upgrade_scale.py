# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0
"""Collect evidence for disposable MLMD scale upgrades."""

import argparse
import json
import re
import subprocess
import time
import uuid
from pathlib import Path
from urllib.request import urlopen

PROBE_INTERVAL = 0.5
RESOURCE_INTERVAL = 2
SERVICE = '/api/v1/namespaces/kubeflow/services/http:ml-pipeline:http/proxy'
SCALE_EXECUTION = 1000001


def request(url):
    with urlopen(url, timeout=2) as response:
        return json.load(response)


def emit(**sample):
    print(json.dumps({'monotonic': time.monotonic(), **sample}), flush=True)


def probe(proxy, run_id, directory):
    states = ('baseline', 'offline', 'native')
    for state in states:
        version = 'v2' if state == 'native' else 'v2beta1'
        while True:
            started = time.monotonic()
            try:
                run = request(f'{proxy}{SERVICE}/apis/{version}/runs/{run_id}')
                available = run.get('run_id') == run_id
            except (OSError, ValueError):
                available = False
            emit(state=state, available=available, started=started)
            if available == (state != 'offline'):
                (directory / state).touch()
                break
            time.sleep(PROBE_INTERVAL)


def resources(proxy, mysql_pod, datadir, tmpdir):
    nodes = request(f'{proxy}/api/v1/nodes')['items']
    while True:
        try:
            memory = {}
            for node in nodes:
                name = node['metadata']['name']
                stats = request(
                    f'{proxy}/api/v1/nodes/{name}/proxy/stats/summary'
                )
                for pod in stats['pods']:
                    if pod['podRef']['namespace'] != 'kubeflow':
                        continue
                    pod_name = pod['podRef']['name']
                    for container in pod['containers']:
                        component = container['name']
                        if (
                            pod_name == mysql_pod
                            or component == 'ml-pipeline-api-server'
                        ):
                            used = container.get('memory', {}).get(
                                'workingSetBytes'
                            )
                            if used is not None:
                                memory[f'{pod_name}/{component}'] = used
            df = subprocess.run(
                [
                    'kubectl',
                    '-n',
                    'kubeflow',
                    'exec',
                    mysql_pod,
                    '-c',
                    'mysql',
                    '--',
                    'df',
                    '-Pk',
                    datadir,
                    tmpdir,
                ],
                check=True,
                capture_output=True,
                text=True,
                timeout=5,
            ).stdout.splitlines()
            volumes = {}
            for label, row in zip(('data', 'tmp'), df[1:], strict=True):
                columns = row.split()
                volumes[label] = {
                    'mount': columns[5],
                    'used_bytes': int(columns[2]) * 1024,
                }
            emit(memory_working_set_bytes=memory, volumes=volumes)
        except (OSError, ValueError, subprocess.SubprocessError) as error:
            emit(error=type(error).__name__)
        time.sleep(RESOURCE_INTERVAL)


def verify_history(endpoint, executions):
    for index in {0, executions // 10 - 1}:
        run_id = f'5ca1e000-0000-4000-8000-{index:012d}'
        source_id = SCALE_EXECUTION + 10 * index
        task_id = str(uuid.uuid5(uuid.NAMESPACE_DNS, f'execution:{source_id}'))
        parent_id = str(
            uuid.uuid5(uuid.NAMESPACE_DNS, f'execution:{source_id - 1}')
        )
        artifact_id = str(
            uuid.uuid5(uuid.NAMESPACE_DNS, f'artifact:{source_id}')
        )
        base = f'{endpoint}/apis/v2'
        task = request(f'{base}/runs/{run_id}/tasks/{task_id}')
        links = request(
            f'{base}/artifact_tasks?run_ids={run_id}&page_size=100'
        )['artifact_tasks']
        if (
            task.get('state') != 'SUCCEEDED'
            or task.get('parent_task_id') != parent_id
            or len(links) != 9
            or not any(
                link['task_id'] == task_id
                and link['artifact_id'] == artifact_id
                and link['key'] == 'dataset'
                for link in links
            )
        ):
            raise ValueError(
                f'migrated scale history did not match run {run_id}'
            )


def read_samples(path):
    return [json.loads(line) for line in path.read_text().splitlines() if line]


def summarize(directory):
    events = read_samples(directory / 'api-probes.jsonl')
    marks = {
        row['name']: row['monotonic']
        for row in read_samples(directory / 'scale-timeline.jsonl')
    }
    samples = read_samples(directory / 'resources.jsonl')
    offline = next(
        row
        for row in events
        if row['state'] == 'offline' and not row['available']
    )
    native = next(
        row for row in events if row['state'] == 'native' and row['available']
    )
    if (
        offline['monotonic'] < marks['shutdown_requested']
        or offline['started'] >= marks['target_start_requested']
        or native['started'] < marks['target_start_requested']
    ):
        raise ValueError('API probe observed a transition outside the cutover')
    baseline = next(
        row
        for row in reversed(samples)
        if row['monotonic'] < marks['shutdown_requested'] and 'volumes' in row
    )
    peaks = dict(baseline['memory_working_set_bytes'])
    disk_growth = dict.fromkeys(baseline['volumes'], 0)
    for row in samples:
        if (
            not baseline['monotonic']
            < row['monotonic']
            <= marks['verification_finished']
        ):
            continue
        for container, value in row.get('memory_working_set_bytes', {}).items():
            peaks[container] = max(peaks.get(container, 0), value)
        for label, volume in row.get('volumes', {}).items():
            growth = (
                volume['used_bytes'] - baseline['volumes'][label]['used_bytes']
            )
            disk_growth[label] = max(disk_growth[label], growth)
    phases = {}
    for filename in ('migration.log', 'startup.log'):
        logfile = directory / filename
        if logfile.exists():
            phases[filename] = re.findall(
                r'MLMD migration (?:phase=|source method=).+',
                logfile.read_text(),
            )
    summary = {
        'observed_outage_seconds': native['monotonic'] - offline['monotonic'],
        'shutdown_to_first_native_read_seconds': native['monotonic']
        - marks['shutdown_requested'],
        'durations_seconds': {
            name: marks[f'{name}_finished'] - marks[f'{name}_started']
            for name in ('drain', 'backup')
        },
        'api_probe_interval_seconds': PROBE_INTERVAL,
        'resource_sample_interval_seconds': RESOURCE_INTERVAL,
        'sampled_peak_working_set_bytes_by_container': peaks,
        'disk_baseline': baseline['volumes'],
        'sampled_peak_disk_growth_bytes': disk_growth,
        'resource_sample_errors': sum('error' in row for row in samples),
        'engine_timings': phases,
    }
    sql_counts = directory / 'migration-sql.json'
    if sql_counts.exists():
        summary['migration_sql'] = json.loads(sql_counts.read_text())
        # The CLI can finish before the API starts. In startup-only mode, the
        # first native read is the externally observed completion boundary.
        finished = marks.get('cli_finished', native['monotonic'])
        summary['migration_seconds'] = finished - marks['migration_invoked']
    checkpoint = directory / 'resume-checkpoint.json'
    if checkpoint.exists():
        summary['resume_checkpoint'] = json.loads(checkpoint.read_text())
    cli_resources = directory / 'cli-resources.txt'
    if cli_resources.exists():
        peak_rss = re.search(
            r'Maximum resident set size \(kbytes\):\s+(\d+)',
            cli_resources.read_text(),
        )
        if not peak_rss:
            raise ValueError('GNU time did not report CLI peak RSS')
        summary['cli_peak_rss_bytes'] = int(peak_rss[1]) * 1024
    return summary


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest='command', required=True)
    probe_command = commands.add_parser('probe')
    probe_command.add_argument('proxy')
    probe_command.add_argument('run_id')
    probe_command.add_argument('directory', type=Path)
    resource_command = commands.add_parser('resources')
    for name in ('proxy', 'mysql_pod', 'datadir', 'tmpdir'):
        resource_command.add_argument(name)
    mark_command = commands.add_parser('mark')
    mark_command.add_argument('name')
    summary_command = commands.add_parser('summarize')
    summary_command.add_argument('directory', type=Path)
    verify_command = commands.add_parser('verify')
    verify_command.add_argument('endpoint')
    verify_command.add_argument('executions', type=int)
    ids_command = commands.add_parser('interruption-ids')
    ids_command.add_argument('executions', type=int)
    args = parser.parse_args()
    if args.command == 'probe':
        probe(args.proxy, args.run_id, args.directory)
    elif args.command == 'resources':
        resources(args.proxy, args.mysql_pod, args.datadir, args.tmpdir)
    elif args.command == 'mark':
        emit(name=args.name)
    elif args.command == 'summarize':
        print(json.dumps(summarize(args.directory), indent=2))
    elif args.command == 'interruption-ids':
        first = SCALE_EXECUTION - 1
        print(
            uuid.uuid5(
                uuid.NAMESPACE_DNS,
                f'execution:{first + args.executions * 2 // 5}',
            ),
            uuid.uuid5(
                uuid.NAMESPACE_DNS, f'execution:{first + args.executions // 2}'
            ),
        )
    else:
        verify_history(args.endpoint, args.executions)


if __name__ == '__main__':
    main()
