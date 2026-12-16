# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0
"""Verify migrated KFP history and exercise the upgraded runtime."""

import argparse
import json
import time
from collections import Counter, defaultdict
from datetime import datetime, timedelta, timezone
from functools import partial
from pathlib import Path
from urllib.parse import urlencode
from urllib.request import Request, urlopen

TASK_STATES = {
    1: 'RUNNING',
    2: 'SUCCEEDED',
    3: 'SKIPPED',
    4: 'FAILED',
    5: 'CACHED',
}
ARTIFACT_TYPES = {
    1: 'Artifact',
    2: 'Model',
    3: 'Dataset',
    4: 'HTML',
    5: 'Markdown',
    6: 'Metric',
    7: 'ClassificationMetric',
    8: 'SlicedClassificationMetric',
}
LINK_TYPES = {
    2: 'TASK_OUTPUT_INPUT',
    3: 'COMPONENT_INPUT',
    8: 'ITERATOR_OUTPUT',
    9: 'OUTPUT',
}


def request_json(
    base_url,
    path,
    params=None,
    *,
    body=None,
    method=None,
    timeout=30,
    allow_empty=False,
):
    query = '?' + urlencode(params, doseq=True) if params else ''
    data = json.dumps(body).encode() if body is not None else None
    request = Request(
        f'{base_url}{path}{query}',
        data=data,
        headers={'Content-Type': 'application/json'},
        method=method,
    )
    with urlopen(request, timeout=timeout) as response:
        payload = response.read()
    return {} if allow_empty and not payload else json.loads(payload)


def verify_history(endpoint, fixtures, *, legacy):
    prefix = '/apis/v2beta1' if legacy else '/apis/v2'
    request = partial(request_json, endpoint + prefix)

    captured = json.loads((fixtures / 'api_runs.json').read_text())
    fixture = json.loads((fixtures / 'migration_fixture.json').read_text())
    expected = fixture['expected']
    captured_by_id = {run['run_id']: run for run in captured.values()}
    listed = request('/runs', {'page_size': 100})['runs']
    assert len(listed) == len(captured_by_id)
    assert {run['run_id'] for run in listed} == set(captured_by_id)
    if legacy:
        for captured_run in captured.values():
            run = request(f'/runs/{captured_run["run_id"]}')
            assert run['state'] == captured_run['state'], run['run_id']
            actual = run['run_details']['task_details']
            original = captured_run['run_details']['task_details']
            assert {task['task_id'] for task in actual} == {
                task['task_id'] for task in original
            }, run['run_id']
        print('Verified released run and task history')
        return

    for run in expected['api']:
        run_id = run['run_id']
        details = request(f'/runs/{run_id}', {'view': 'FULL'})
        assert details['state'] == captured_by_id[run_id]['state'], run_id
        expected_ids = set(run['task_ids'])
        detail_tasks = details.get('tasks', [])
        assert len(detail_tasks) == len(expected_ids), run_id
        assert {task['task_id'] for task in detail_tasks} == expected_ids, (
            run_id
        )
        tasks = request(f'/runs/{run_id}/tasks', {'page_size': 100}).get(
            'tasks', []
        )
        assert len(tasks) == len(expected_ids), run_id
        assert {task['task_id'] for task in tasks} == expected_ids, run_id

    task_fields_by_id = {
        task['target_uuid']: task['fields'] for task in expected['tasks']
    }
    for task_id, fields in task_fields_by_id.items():
        run_id = fields['RunUUID']
        result = request(f'/runs/{run_id}/tasks/{task_id}')
        assert result['task_id'] == task_id, task_id
        assert result.get('name', '') == fields['Name'], task_id
        assert result.get('state') == TASK_STATES[fields['State']], task_id
        assert (result.get('parent_task_id') or None) == fields[
            'ParentTaskUUID'
        ], task_id
        captured_producer = (
            fields.get('StatusMetadata', {})
            .get('customProperties', {})
            .get('cached_task_id')
        )
        assert (result.get('cached_task_id') or None) == fields.get(
            'CachedTaskUUID', captured_producer
        ), task_id

    artifacts = request(
        '/artifacts', {'namespace': 'kubeflow', 'page_size': 100}
    )['artifacts']
    assert len(artifacts) == len(expected['artifacts'])
    assert {artifact['artifact_id'] for artifact in artifacts} == {
        artifact['target_uuid'] for artifact in expected['artifacts']
    }
    display_names_by_source = {
        f'mlmd.artifacts[id={prop["artifact_id"]}]': prop['string_value']
        for prop in fixture['source']['mlmd']['artifact_properties']
        if prop['is_custom_property']
        and prop['name'] == 'display_name'
        and prop['string_value'] is not None
    }
    metrics_by_source = {}
    for artifact in expected['artifacts']:
        fields = artifact['fields']
        if fields['Type'] == 6:
            metrics_by_source.setdefault(artifact['source'], {})[
                artifact['metric_name']
            ] = fields['NumberValue']
    for artifact in expected['artifacts']:
        artifact_id = artifact['target_uuid']
        fields = artifact['fields']
        result = request(f'/artifacts/{artifact_id}')
        assert result['artifact_id'] == artifact_id, artifact_id
        assert result.get('name', '') == fields['Name'], artifact_id
        assert result.get('type') == ARTIFACT_TYPES[fields['Type']], artifact_id
        assert result.get('uri') == fields['URI'], (artifact_id, 'uri')
        source = artifact['source']
        metadata = dict(fields['Metadata'] or {})
        # The API exposes the retained custom properties, including the source
        # display name and the full metric set on every split row.
        if source in display_names_by_source:
            metadata['display_name'] = display_names_by_source[source]
        if fields['Type'] == 6:
            metadata.update(metrics_by_source[source])
        assert result.get('metadata', {}) == metadata, (artifact_id, 'metadata')
        assert result.get('number_value') == fields['NumberValue'], artifact_id

    links = request(
        '/artifact_tasks',
        {
            'run_ids': [run['run_id'] for run in expected['api']],
            'page_size': 100,
        },
    )['artifact_tasks']
    links_by_id = {link['id']: link for link in links}
    assert len(links) == len(links_by_id) == len(expected['artifact_tasks'])
    artifact_outputs_by_task = defaultdict(set)
    for row in expected['artifact_tasks']:
        link_id = row['target_uuid']
        result, fields = links_by_id[link_id], row['fields']
        assert result['artifact_id'] == fields['ArtifactID'], link_id
        assert result['run_id'] == fields['RunUUID'], link_id
        assert result['task_id'] == fields['TaskID'], link_id
        assert result['key'] == fields['ArtifactKey'], link_id
        link_type = LINK_TYPES[fields['Type']]
        assert result['type'] == link_type, link_id
        if link_type in ('OUTPUT', 'ITERATOR_OUTPUT'):
            artifact_outputs_by_task[fields['TaskID']].add(
                (fields['ArtifactKey'], fields['ArtifactID'])
            )
        producer = fields.get('Producer')
        expected_producer = None
        if producer is not None:
            expected_producer = {}
            if producer.get('taskName'):
                expected_producer['task_name'] = producer['taskName']
            if producer.get('iteration') is not None:
                expected_producer['iteration'] = str(producer['iteration'])
        assert result.get('producer') == expected_producer, link_id
    cache_candidates = {
        task['target_uuid']: task['native_fingerprint']
        for task in expected['cache_backfill']
        if task.get('native_fingerprint')
    }
    fingerprint_counts = Counter(cache_candidates.values())
    # A unique fingerprint makes the expected cache hit independent of ordering.
    task_id = next(
        (
            candidate_id
            for candidate_id, fingerprint in cache_candidates.items()
            if fingerprint_counts[fingerprint] == 1
            and task_fields_by_id[candidate_id].get('OutputParameters')
            and artifact_outputs_by_task.get(candidate_id)
        ),
        None,
    )
    if task_id is None:
        raise RuntimeError(
            'The migration fixture needs a cache-backfill producer with a '
            'unique native fingerprint and both parameter and artifact outputs'
        )
    response = request(
        '/tasks:findCached',
        method='POST',
        body={
            'namespace': 'kubeflow',
            'cache_fingerprint': cache_candidates[task_id],
        },
    )
    cached_task = response.get('task', {})
    assert cached_task.get('task_id') == task_id, (task_id, response)
    outputs = cached_task.get('outputs', {})
    assert {
        p['parameter_key']: p.get('value')
        for p in outputs.get('parameters', [])
    } == {
        p['parameterKey']: p.get('value')
        for p in task_fields_by_id[task_id]['OutputParameters']
    }, (task_id, 'cached output parameters')
    assert {
        (group['artifact_key'], artifact['artifact_id'])
        for group in outputs.get('artifacts', [])
        for artifact in group.get('artifacts', [])
    } == artifact_outputs_by_task[task_id], (task_id, 'cached output artifacts')
    print('Verified native run, task, artifact, lineage, and cache reads')


def wait_for(description, fetch):
    deadline = time.monotonic() + 300
    while time.monotonic() < deadline:
        result = fetch()
        if result is not None:
            return result
        time.sleep(2)
    raise RuntimeError(f'Timed out waiting for {description}')


def verify_run(request, run_id, text):
    def succeeded():
        run = request(f'/runs/{run_id}')
        state = run.get('state')
        if state in ('FAILED', 'CANCELED', 'SKIPPED', 'ERROR'):
            raise RuntimeError(f'Run {run_id} reached {state}')
        return run if state == 'SUCCEEDED' else None

    run = wait_for(f'run {run_id} to succeed', succeeded)
    tasks = request(f'/runs/{run_id}/tasks', params={'page_size': 100})
    by_name = {task.get('name'): task for task in tasks.get('tasks', [])}
    checked = {}
    for name in ('producer', 'consumer'):
        task_id = by_name[name]['task_id']
        task = request(f'/runs/{run_id}/tasks/{task_id}')
        assert task['state'] == 'SUCCEEDED', (run_id, name, task['state'])
        checked[name] = task
    outputs = checked['producer']['outputs']['parameters']
    # The fixture uses echo, and the launcher preserves the newline in STRING outputs.
    assert {item['parameter_key']: item['value'] for item in outputs} == {
        'output_value': f'{text}, this is an output parameter\n'
    }, (run_id, outputs)
    return {'run': run, 'tasks': checked}


def exercise_runtime(request, spec):
    # Exercise the launcher on both runs, even if the fixture cache is warm.
    for task in spec['root']['dag']['tasks'].values():
        task['cachingOptions'] = {'enableCache': False}
    experiment = request(
        '/experiments',
        method='POST',
        body={'display_name': 'mlmd-upgrade-smoke'},
    )['experiment_id']
    common = {
        'experiment_id': experiment,
        'pipeline_spec': spec,
        'service_account': 'pipeline-runner',
    }
    one_off_text = 'after-upgrade-one-off'
    one_off = request(
        '/runs',
        method='POST',
        body={
            **common,
            'display_name': one_off_text,
            'runtime_config': {'parameters': {'text': one_off_text}},
        },
    )['run_id']

    recurring_text = 'after-upgrade-recurring'
    start = datetime.now(timezone.utc).replace(microsecond=0)
    end = start + timedelta(seconds=30)
    recurring = request(
        '/recurringruns',
        method='POST',
        body={
            **common,
            'display_name': recurring_text,
            'runtime_config': {'parameters': {'text': recurring_text}},
            'mode': 'ENABLE',
            'max_concurrency': 1,
            'no_catchup': True,
            'trigger': {
                'periodic_schedule': {
                    'start_time': start.isoformat(),
                    'end_time': end.isoformat(),
                    'interval_second': 20,
                }
            },
        },
    )['recurring_run_id']

    def scheduled_run_id():
        runs = request(
            '/runs',
            params={'experiment_id': experiment, 'page_size': 100},
        ).get('runs', [])
        scheduled = [
            run for run in runs if run.get('recurring_run_id') == recurring
        ]
        assert len(scheduled) <= 1, scheduled
        return scheduled[0]['run_id'] if scheduled else None

    scheduled = wait_for(
        f'a run from recurring schedule {recurring}', scheduled_run_id
    )
    completed = {
        'recurring_run_id': recurring,
        'one_off': verify_run(request, one_off, one_off_text),
        'recurring': verify_run(request, scheduled, recurring_text),
    }
    request(f'/recurringruns/{recurring}:disable', method='POST', body={})

    def disabled():
        schedule = request(f'/recurringruns/{recurring}')
        return schedule if schedule['status'] == 'DISABLED' else None

    wait_for(f'recurring schedule {recurring} to be disabled', disabled)
    assert scheduled_run_id() == scheduled
    return completed


def main(argv=None) -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest='command', required=True)
    history = commands.add_parser('history')
    history.add_argument('endpoint')
    history.add_argument('fixtures', type=Path)
    history.add_argument('--legacy', action='store_true')
    runtime = commands.add_parser('runtime')
    runtime.add_argument('endpoint')
    runtime.add_argument('pipeline', type=Path)
    args = parser.parse_args(argv)

    if args.command == 'history':
        verify_history(args.endpoint, args.fixtures, legacy=args.legacy)
    else:
        import yaml

        request = partial(
            request_json,
            args.endpoint + '/apis/v2',
            timeout=15,
            allow_empty=True,
        )
        spec = yaml.safe_load(args.pipeline.read_text())
        print(json.dumps(exercise_runtime(request, spec)))


if __name__ == '__main__':
    main()
