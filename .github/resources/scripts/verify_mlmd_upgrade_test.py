# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

import io
import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch
from urllib.parse import parse_qs, urlsplit

import verify_mlmd_upgrade as verifier


class VerifyMLMDUpgradeTest(unittest.TestCase):
    def test_legacy_history_uses_released_routes_and_checks_task_ids(self):
        run = {
            'run_id': 'run',
            'state': 'SUCCEEDED',
            'run_details': {'task_details': [{'task_id': 'original'}]},
        }
        responses = {'/runs': {'runs': [run]}, '/runs/run': run}

        def open_response(request, *, timeout):
            url = urlsplit(request.full_url)
            self.assertTrue(url.path.startswith('/apis/v2beta1/'))
            self.assertEqual(request.get_method(), 'GET')
            self.assertEqual(timeout, 30)
            return io.BytesIO(
                json.dumps(
                    responses[url.path.removeprefix('/apis/v2beta1')]
                ).encode()
            )

        with tempfile.TemporaryDirectory() as directory:
            fixtures = Path(directory)
            (fixtures / 'api_runs.json').write_text(json.dumps({'run': run}))
            (fixtures / 'migration_fixture.json').write_text('{"expected": {}}')
            argv = ['history', 'http://localhost', directory, '--legacy']
            with patch.object(verifier, 'urlopen', side_effect=open_response):
                verifier.main(argv)
                responses['/runs/run'] = {
                    **run,
                    'run_details': {'task_details': [{'task_id': 'different'}]},
                }
                with self.assertRaises(AssertionError):
                    verifier.main(argv)

    def test_native_history_and_cache_outputs_from_fixture(self):
        run = {
            'run_id': 'run',
            'state': 'SUCCEEDED',
            'tasks': [{'task_id': 'task'}],
        }
        task = {
            'task_id': 'task',
            'state': 'SUCCEEDED',
            'name': 'produce',
            'cached_task_id': 'cached-producer',
        }
        artifact = {
            'artifact_id': 'artifact',
            'name': 'dataset',
            'type': 'Dataset',
            'uri': 'minio://bucket/dataset',
            'metadata': {'label': 'retained', 'display_name': 'dataset'},
        }
        metric = {
            **artifact,
            'artifact_id': 'metric',
            'name': 'accuracy',
            'type': 'Metric',
            'number_value': 0.75,
            'metadata': {
                'label': 'retained',
                'display_name': 'metrics',
                'accuracy': 0.75,
                'loss': 0.25,
            },
        }
        secondary_metric = {
            **metric,
            'artifact_id': 'secondary-metric',
            'name': 'loss',
            'number_value': 0.25,
        }
        link = {
            'id': 'link',
            'artifact_id': 'artifact',
            'run_id': 'run',
            'task_id': 'task',
            'key': 'dataset',
            'type': 'OUTPUT',
            'producer': {'task_name': 'produce'},
        }
        iterator_link = {
            **link,
            'id': 'iterator-link',
            'artifact_id': 'metric',
            'key': 'metric',
            'type': 'ITERATOR_OUTPUT',
            'producer': {'task_name': 'produce', 'iteration': '0'},
        }
        outputs = {
            'parameters': [{'parameter_key': 'Output', 'value': 'value'}],
            'artifacts': [
                {'artifact_key': 'dataset', 'artifacts': [artifact]},
                {'artifact_key': 'metric', 'artifacts': [metric]},
            ],
        }
        fixture = {
            'source': {
                'mlmd': {
                    'artifact_properties': [
                        {
                            'artifact_id': artifact_id,
                            'name': 'display_name',
                            'is_custom_property': 1,
                            'string_value': display_name,
                        }
                        for artifact_id, display_name in (
                            (1, 'dataset'),
                            (2, 'metrics'),
                        )
                    ]
                }
            },
            'expected': {
                'api': [{'run_id': 'run', 'task_ids': ['task']}],
                'tasks': [
                    {
                        'target_uuid': 'task',
                        'fields': {
                            'RunUUID': 'run',
                            'ParentTaskUUID': None,
                            'Name': 'produce',
                            'State': 2,
                            'StatusMetadata': {
                                'customProperties': {
                                    'cached_task_id': 'cached-producer',
                                },
                            },
                            'OutputParameters': [
                                {'parameterKey': 'Output', 'value': 'value'}
                            ],
                        },
                    }
                ],
                'artifacts': [
                    {
                        'source': 'mlmd.artifacts[id=2]',
                        'target_uuid': 'secondary-metric',
                        'metric_name': 'loss',
                        'fields': {
                            'Name': 'loss',
                            'Type': 6,
                            'URI': secondary_metric['uri'],
                            'Metadata': {'label': 'retained'},
                            'NumberValue': 0.25,
                        },
                    },
                    {
                        'source': 'mlmd.artifacts[id=2]',
                        'target_uuid': 'metric',
                        'metric_name': 'accuracy',
                        'fields': {
                            'Name': 'accuracy',
                            'Type': 6,
                            'URI': metric['uri'],
                            'Metadata': {'label': 'retained', 'loss': 0.25},
                            'NumberValue': 0.75,
                        },
                    },
                    {
                        'source': 'mlmd.artifacts[id=1]',
                        'target_uuid': 'artifact',
                        'fields': {
                            'Name': 'dataset',
                            'Type': 3,
                            'URI': artifact['uri'],
                            'Metadata': {'label': 'retained'},
                            'NumberValue': None,
                        },
                    },
                ],
                'artifact_tasks': [
                    {
                        'target_uuid': 'link',
                        'fields': {
                            'ArtifactID': 'artifact',
                            'RunUUID': 'run',
                            'TaskID': 'task',
                            'ArtifactKey': 'dataset',
                            'Type': 9,
                            'Producer': {'taskName': 'produce'},
                        },
                    },
                    {
                        'target_uuid': 'iterator-link',
                        'fields': {
                            'ArtifactID': 'metric',
                            'RunUUID': 'run',
                            'TaskID': 'task',
                            'ArtifactKey': 'metric',
                            'Type': 8,
                            'Producer': {
                                'taskName': 'produce',
                                'iteration': '0',
                            },
                        },
                    },
                ],
                'cache_backfill': [
                    {
                        'source': 'mlmd.executions[id=3]',
                        'target_uuid': 'task',
                        'native_fingerprint': 'fingerprint',
                    }
                ],
            },
        }
        responses = {
            '/runs': {'runs': [run]},
            '/runs/run': run,
            '/runs/run/tasks': {'tasks': [task]},
            '/runs/run/tasks/task': task,
            '/artifacts': {'artifacts': [artifact, metric, secondary_metric]},
            '/artifacts/artifact': artifact,
            '/artifacts/metric': metric,
            '/artifacts/secondary-metric': secondary_metric,
            '/artifact_tasks': {'artifact_tasks': [link, iterator_link]},
            '/tasks:findCached': {'task': {**task, 'outputs': outputs}},
        }

        def open_response(request, timeout):
            url = urlsplit(request.full_url)
            self.assertTrue(url.path.startswith('/apis/v2/'))
            route = url.path.removeprefix('/apis/v2')
            self.assertEqual(timeout, 30)
            self.assertEqual(
                request.get_method(),
                'POST' if route == '/tasks:findCached' else 'GET',
            )
            if route == '/artifact_tasks':
                self.assertEqual(parse_qs(url.query)['run_ids'], ['run'])
            if route == '/tasks:findCached':
                self.assertEqual(
                    json.loads(request.data),
                    {
                        'namespace': 'kubeflow',
                        'cache_fingerprint': 'fingerprint',
                    },
                )
            return io.BytesIO(json.dumps(responses[route]).encode())

        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory)
            (path / 'api_runs.json').write_text(json.dumps({'run': run}))
            (path / 'migration_fixture.json').write_text(json.dumps(fixture))
            argv = ['history', 'http://localhost', directory]
            with patch.object(verifier, 'urlopen', side_effect=open_response):
                verifier.main(argv)
                for route, field, replacement in (
                    ('/runs/run/tasks/task', 'state', 'FAILED'),
                    ('/runs/run/tasks/task', 'cached_task_id', ''),
                    ('/artifacts/artifact', 'uri', 'minio://bucket/wrong'),
                    ('/tasks:findCached', 'task', {}),
                    ('/tasks:findCached', 'task', task),
                    (
                        '/tasks:findCached',
                        'task',
                        {
                            **task,
                            'outputs': {**outputs, 'artifacts': []},
                        },
                    ),
                    (
                        '/artifacts/metric',
                        'metadata',
                        {**metric['metadata'], 'accuracy': 0.5},
                    ),
                    (
                        '/artifacts/secondary-metric',
                        'metadata',
                        {'label': 'retained', 'accuracy': 0.75, 'loss': 0.25},
                    ),
                    (
                        '/artifacts/artifact',
                        'metadata',
                        {**artifact['metadata'], 'display_name': 'wrong'},
                    ),
                    ('/artifact_tasks', 'artifact_tasks', [link, link]),
                    (
                        '/artifact_tasks',
                        'artifact_tasks',
                        [{**link, 'type': 'TASK_OUTPUT_INPUT'}, iterator_link],
                    ),
                    (
                        '/artifact_tasks',
                        'artifact_tasks',
                        [
                            link,
                            {
                                **iterator_link,
                                'producer': {'task_name': 'produce'},
                            },
                        ],
                    ),
                ):
                    with (
                        self.subTest(route=route),
                        patch.dict(responses[route], {field: replacement}),
                    ):
                        with self.assertRaises(AssertionError):
                            verifier.main(argv)

                candidate = fixture['expected']['cache_backfill'][0]
                del candidate['native_fingerprint']
                candidate['reason'] = 'producer cache row is unverified'
                (path / 'migration_fixture.json').write_text(
                    json.dumps(fixture)
                )
                with self.assertRaisesRegex(
                    RuntimeError, 'unique native fingerprint'
                ):
                    verifier.main(argv)
