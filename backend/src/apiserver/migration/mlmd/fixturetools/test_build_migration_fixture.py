"""Check design branches without changing the released source snapshot."""

import base64
import errno
import io
import json
import os
import runpy
import subprocess
import sys
import tempfile
import unittest
from copy import deepcopy
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, call, patch

import yaml
from build_migration_fixture import (
    LEGACY_FINGERPRINT_FIELD,
    build_expected,
    cache_fingerprint_request,
    decode_execution_parameters,
    dispositions,
    edge_identity,
    identity,
    property_index,
    property_value,
    source_from_sql,
)
from google.protobuf.json_format import MessageToDict, ParseDict
from google.protobuf.struct_pb2 import Struct
from run_fixture import capture_runs


def encode_parameters(fields: dict) -> str:
    encoded = ParseDict(fields, Struct()).SerializeToString()
    return 'mlmd-struct::' + base64.b64encode(encoded).decode()


class ReleasedPipelineCasesTest(unittest.TestCase):
    def test_numeric_fan_in_and_cached_rerun(self) -> None:
        source = source_from_sql()
        runs = {run['DisplayName']: run for run in source['kfp']['run_details']}
        mlmd = source['mlmd']
        props = property_index(
            mlmd['execution_properties'], 'execution_id'
        ).custom

        def executions(case: str) -> dict[int, dict]:
            run_type = next(
                row['id']
                for row in mlmd['types']
                if row['name'] == 'system.PipelineRun'
            )
            context = next(
                row['id']
                for row in mlmd['contexts']
                if row['name'] == runs[case]['UUID']
                and row['type_id'] == run_type
            )
            execution_ids = {
                row['execution_id']
                for row in mlmd['associations']
                if row['context_id'] == context
            }
            return {
                row['id']: row
                for row in mlmd['executions']
                if row['id'] in execution_ids
            }

        def parameters(execution_id: int, direction: str) -> dict:
            return MessageToDict(
                decode_execution_parameters(
                    property_value(props[execution_id], direction)
                )
            )

        producers = {
            execution_id
            for execution_id, row in executions('parameters').items()
            if row['last_known_state'] == 3  # MLMD COMPLETE
            and property_value(props[execution_id], 'task_name')
            in {'double', 'add', 'add-container'}
        }
        self.assertCountEqual(
            [property_value(props[i], 'task_name') for i in producers],
            ['double', 'double', 'double', 'add', 'add-container'],
        )
        for execution_id in producers:
            name = property_value(props[execution_id], 'task_name')
            if name == 'double':
                value = parameters(execution_id, 'inputs')['num']
                self.assertEqual(
                    parameters(execution_id, 'outputs')['Output'], 2 * value
                )
            else:
                self.assertEqual(
                    parameters(execution_id, 'inputs')['nums'], [2, 4, 6]
                )
                key = 'sum' if name == 'add-container' else 'Output'
                self.assertEqual(parameters(execution_id, 'outputs')[key], 12)
        cached_producers = []
        for execution_id, row in executions('parameters-cached').items():
            if row['last_known_state'] != 5:  # MLMD CACHED
                continue
            producer = int(
                property_value(props[execution_id], 'cached_execution_id')
            )
            self.assertIn(producer, producers)
            self.assertEqual(
                parameters(execution_id, 'inputs'),
                parameters(producer, 'inputs'),
            )
            self.assertEqual(
                parameters(execution_id, 'outputs'),
                parameters(producer, 'outputs'),
            )
            cached_producers.append(producer)
        self.assertCountEqual(cached_producers, producers)

    def test_failed_conditional_fan_in_and_standalone_metric(self) -> None:
        source = source_from_sql()
        runs = {run['DisplayName']: run for run in source['kfp']['run_details']}
        failed = runs['math']
        self.assertEqual(failed['State'], 'FAILED')
        nodes = json.loads(failed['WorkflowRuntimeManifest'])['status'][
            'nodes'
        ].values()
        self.assertTrue(
            any(
                node['displayName'] == 'condition-3'
                and node['phase'] == 'Skipped'
                for node in nodes
            )
        )
        self.assertTrue(
            any(
                node['displayName'] == 'condition-4-driver(0)'
                and node['phase'] == 'Failed'
                and 'resolveUpstreamParameters' in node.get('message', '')
                for node in nodes
            )
        )
        mlmd = source['mlmd']
        metric_ids = {
            row['artifact_id']
            for row in mlmd['artifact_properties']
            if row['name'] == 'accuracy'
            and row['double_value'] is not None
            and 0 <= row['double_value'] <= 100
        }
        metric_executions = {
            execution['id']
            for execution in mlmd['executions']
            if (execution['name'] or '').endswith('/output-metrics/-1')
        }
        self.assertTrue(
            any(
                event['execution_id'] in metric_executions
                and event['artifact_id'] in metric_ids
                and event['type'] == 4
                for event in mlmd['events']
            ),
            'standalone output-metrics execution must publish numeric accuracy',
        )


def structure_executions(source: dict) -> dict[str, int]:
    mlmd = source['mlmd']
    (run,) = (
        row
        for row in source['kfp']['run_details']
        if row['DisplayName'] == 'structure'
    )
    (run_type,) = (
        row['id']
        for row in mlmd['types']
        if row['name'] == 'system.PipelineRun'
    )
    (run_context,) = (
        row['id']
        for row in mlmd['contexts']
        if row['type_id'] == run_type and row['name'] == run['UUID']
    )
    execution_ids = {
        row['execution_id']
        for row in mlmd['associations']
        if row['context_id'] == run_context
    }
    (root,) = (
        row['id']
        for row in mlmd['executions']
        if row['id'] in execution_ids and row['name'] == f'run/{run["UUID"]}'
    )
    props = property_index(mlmd['execution_properties'], 'execution_id').custom

    def child(parent: int, name: str, iteration: int | None = None) -> int:
        (result,) = (
            execution_id
            for execution_id in execution_ids
            if property_value(props[execution_id], 'parent_dag_id') == parent
            and property_value(props[execution_id], 'task_name') == name
            and property_value(props[execution_id], 'iteration_index')
            == iteration
        )
        return result

    exit_handler = child(root, 'exit-handler-1')
    loop = child(exit_handler, 'for-loop-3')
    first = child(loop, 'for-loop-3', 0)
    second = child(loop, 'for-loop-3', 1)
    first_dag = child(first, 'release-218-source-inner')
    second_dag = child(second, 'release-218-source-inner')
    return {
        'root': root,
        'loop': loop,
        'first': first,
        'second': second,
        'first_dag': first_dag,
        'second_dag': second_dag,
        'first_consumer': child(first_dag, 'consume'),
        'second_consumer': child(second_dag, 'consume'),
        'root_consumer': child(root, 'consume'),
        'importer': child(exit_handler, 'importer'),
    }


class MigrationFixtureDesignTest(unittest.TestCase):
    def setUp(self) -> None:
        self.source = source_from_sql()
        first_run = next(
            row['UUID']
            for row in self.source['kfp']['run_details']
            if row['DisplayName'] == 'success-first'
        )
        executions = self.source['mlmd']['executions']
        root_id = next(
            row['id'] for row in executions if row['name'] == f'run/{first_run}'
        )
        self.first_producer = next(
            row['id']
            for row in executions
            if row['name'] == f'task/{root_id}/produce/-1'
        )
        self.first_producer_ref = f'mlmd.executions[id={self.first_producer}]'
        log_events = {
            row['event_id']
            for row in self.source['mlmd']['event_paths']
            if row['step_key'] == 'executor-logs'
        }
        self.first_logs = next(
            row['artifact_id']
            for row in self.source['mlmd']['events']
            if row['execution_id'] == self.first_producer
            and row['id'] in log_events
        )

    def test_optimized_check_rejects_stale_file_without_writing(self) -> None:
        command = """
from pathlib import Path
import build_migration_fixture as fixture
import sys
fixture.FIXTURE_DIR = Path(sys.argv[1])
fixture.write_or_check('fixture.json', 'expected', True)
"""
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'fixture.json'
            argv = [sys.executable, '-O', '-c', command, directory]
            for content in ('stale', 'expected'):
                with self.subTest(content=content):
                    path.write_text(content)
                    os.utime(path, (1, 1))
                    original_mtime = path.stat().st_mtime_ns
                    result = subprocess.run(
                        argv,
                        cwd=Path(__file__).resolve().parent,
                        capture_output=True,
                        text=True,
                        check=False,
                    )
                    self.assertEqual(content, path.read_text())
                    self.assertEqual(original_mtime, path.stat().st_mtime_ns)
                    if content == 'stale':
                        self.assertNotEqual(0, result.returncode)
                        self.assertIn('fixture.json differs', result.stderr)
                    else:
                        self.assertEqual(0, result.returncode, result.stderr)

    def test_artifact_disposition_uses_expected_source_selector(self) -> None:
        expected, _ = build_expected(self.source)
        fields = {
            row['source']: row for row in dispositions(self.source, expected)
        }
        self.assertEqual(
            [
                'expected.artifacts[source=mlmd.artifacts[id=1]].fields.URI',
                'expected.artifacts[source=mlmd.artifacts[id=1]].fields.URIHash',
            ],
            fields['mlmd.artifacts[1].uri']['targets'],
        )
        artifact = next(
            row
            for row in expected['artifacts']
            if row['target_uuid'] == identity('artifact', 1)
        )
        del artifact['fields']['URI']
        with self.assertRaisesRegex(
            ValueError, 'unresolved artifact target .*URI'
        ):
            dispositions(self.source, expected)

    def test_parent_disposition_rejects_conflicting_native_uuid(self) -> None:
        expected, _ = build_expected(self.source)
        child = next(
            row['fields']
            for row in expected['tasks']
            if row['source'] == self.first_producer_ref
        )
        dispositions(self.source, expected)
        for parent in (None, identity('execution', 5)):
            with self.subTest(parent=parent):
                child['ParentTaskUUID'] = parent
                with self.assertRaisesRegex(ValueError, 'ParentTaskUUID'):
                    dispositions(self.source, expected)

    def test_equivalent_events_share_native_edge_identity(self) -> None:
        mlmd = self.source['mlmd']
        event = next(row for row in mlmd['events'] if row['id'] == 1)
        mlmd['events'].append(dict(event, id=99000))
        mlmd['event_paths'].extend(
            dict(row, event_id=99000)
            for row in list(mlmd['event_paths'])
            if row['event_id'] == 1
        )
        expected, _ = build_expected(self.source)
        self.assertTrue(
            any(
                row['source'] == 'mlmd.events[id=99000]'
                and row['reason']
                == 'equivalent event already produced the same native link'
                for row in expected['skips']
            )
        )

    def test_root_completion_does_not_override_other_execution_states(
        self,
    ) -> None:
        mlmd = self.source['mlmd']
        run = next(
            row
            for row in self.source['kfp']['run_details']
            if row['DisplayName'] == 'structure'
        )
        root_name = f'run/{run["UUID"]}'
        root = next(
            row for row in mlmd['executions'] if row['name'] == root_name
        )
        children = {
            row['execution_id']
            for row in mlmd['execution_properties']
            if row['name'] == 'parent_dag_id' and row['int_value'] == root['id']
        }
        nested = next(
            row
            for row in mlmd['executions']
            if row['id'] in children and row['type_id'] == root['type_id']
        )
        nested['last_known_state'] = 2  # RUNNING
        # Leave the nested DAG incomplete so this test isolates root repair.
        nested_count = next(
            row
            for row in mlmd['execution_properties']
            if row['execution_id'] == nested['id']
            and row['name'] == 'total_dag_tasks'
        )
        nested_count['int_value'] += 1
        for name, execution_state, run_state, want_state in (
            ('unverified-root', 2, 'SUCCEEDED', 1),
            (root_name, 2, 'RUNNING', 1),
            (root_name, 3, 'FAILED', 2),
        ):
            with self.subTest(
                name=name, execution_state=execution_state, run_state=run_state
            ):
                root['name'] = name
                root['last_known_state'] = execution_state
                run['State'] = run_state
                expected, _ = build_expected(self.source)
                tasks = {
                    row['target_uuid']: row['fields']
                    for row in expected['tasks']
                }
                root_task = tasks[identity('execution', root['id'])]
                self.assertEqual(
                    (want_state, 0),
                    (root_task['State'], root_task['FinishedInSec']),
                )
                nested_task = tasks[identity('execution', nested['id'])]
                self.assertEqual(
                    (1, 0), (nested_task['State'], nested_task['FinishedInSec'])
                )

    def test_imported_canceled_root_is_distinct_from_an_untaken_branch(
        self,
    ) -> None:
        mlmd = self.source['mlmd']
        run = next(
            row
            for row in self.source['kfp']['run_details']
            if row['DisplayName'] == 'success-first'
        )
        root_name = f'run/{run["UUID"]}'
        root = next(
            row for row in mlmd['executions'] if row['name'] == root_name
        )
        children = {
            row['execution_id']
            for row in mlmd['execution_properties']
            if row['name'] == 'parent_dag_id' and row['int_value'] == root['id']
        }
        branch = next(
            row
            for row in mlmd['executions']
            if row['id'] in children and row['last_known_state'] == 6
        )
        run['ImportedFrom'] = 'source-installation'
        root['last_known_state'] = 6
        transfer_properties = {}
        for execution in (root, branch):
            execution_id = execution['id']
            for key, value in (
                ('kfp_transfer_source', run['ImportedFrom']),
                (
                    'kfp_transfer_original',
                    json.dumps(
                        {
                            'name': execution['name'],
                            'last_known_state': 'CANCELED',
                        }
                    ),
                ),
            ):
                prop = {
                    'execution_id': execution_id,
                    'name': key,
                    'is_custom_property': 1,
                    'int_value': None,
                    'double_value': None,
                    'bool_value': None,
                    'string_value': value,
                }
                mlmd['execution_properties'].append(prop)
                transfer_properties[execution_id, key] = prop
            execution['name'] = (
                f'kfp-transfer-0123456789abcdef01234567-executions-{execution_id}'
            )

        root_original = transfer_properties[root['id'], 'kfp_transfer_original']
        root_source = transfer_properties[root['id'], 'kfp_transfer_source']
        original = root_original['string_value']
        for run_state, transfer_source, original_node, want_root_state in (
            ('CANCELED', run['ImportedFrom'], original, 4),
            ('SKIPPED', run['ImportedFrom'], original, 3),
            ('CANCELED', 'other-installation', original, 3),
            ('CANCELED', run['ImportedFrom'], '{', 3),
            (
                'CANCELED',
                run['ImportedFrom'],
                json.dumps(
                    {'name': 'condition-1', 'last_known_state': 'CANCELED'}
                ),
                3,
            ),
        ):
            with self.subTest(
                run_state=run_state,
                transfer_source=transfer_source,
                original_node=original_node,
            ):
                run['State'] = run_state
                root_source['string_value'] = transfer_source
                root_original['string_value'] = original_node
                expected, _ = build_expected(self.source)
                tasks = {
                    row['target_uuid']: row['fields']
                    for row in expected['tasks']
                }
                self.assertEqual(
                    want_root_state,
                    tasks[identity('execution', root['id'])]['State'],
                )
                self.assertEqual(
                    3, tasks[identity('execution', branch['id'])]['State']
                )
                projected_run = next(
                    row['fields']
                    for row in expected['run_details']
                    if row['fields']['UUID'] == run['UUID']
                )
                self.assertEqual(run_state, projected_run['State'])

    def test_released_parameters_preserve_values_and_verified_producers(
        self,
    ) -> None:
        expected, unresolved = build_expected(self.source)
        tasks = {row['source']: row['fields'] for row in expected['tasks']}
        producer = tasks[self.first_producer_ref]
        consumer = tasks['mlmd.executions[id=4]']
        self.assertEqual(
            [
                {
                    'parameterKey': 'seed',
                    'value': 'fixture',
                    'type': 'COMPONENT_INPUT',
                }
            ],
            producer.get('InputParameters'),
        )
        self.assertEqual(
            [
                {
                    'parameterKey': 'Output',
                    'value': 'fixture-produced',
                    'type': 'OUTPUT',
                    'producer': {'taskName': 'produce'},
                }
            ],
            producer.get('OutputParameters'),
        )
        self.assertEqual(
            [
                {
                    'parameterKey': 'value',
                    'value': 'fixture-produced',
                    'type': 'TASK_OUTPUT_INPUT',
                    'producer': {'taskName': 'produce'},
                }
            ],
            consumer.get('InputParameters'),
        )
        structure_run = next(
            row['UUID']
            for row in self.source['kfp']['run_details']
            if row['DisplayName'] == 'structure'
        )
        loop_ref, loop = next(
            (source, task)
            for source, task in tasks.items()
            if task['RunUUID'] == structure_run
            and task['Name'] == 'for-loop-3'
            and 'iterationCount' in task['TypeAttrs']
        )
        iteration = next(
            task
            for task in tasks.values()
            if task['ParentTaskUUID'] == loop['UUID']
            and task['TypeAttrs'].get('iterationIndex') == '0'
        )
        self.assertEqual(
            [
                {
                    'parameterKey': 'pipelinechannel--loop-item-param-2',
                    'value': ['one', 'two'],
                }
            ],
            loop.get('InputParameters'),
        )
        self.assertEqual(
            [
                {
                    'parameterKey': 'pipelinechannel--loop-item-param-2',
                    'value': 'one',
                    'type': 'ITERATOR_INPUT',
                    'producer': {'taskName': 'for-loop-3', 'iteration': '0'},
                }
            ],
            iteration.get('InputParameters'),
        )
        self.assertTrue(
            any(
                item['source'] == loop_ref
                and 'execution_properties.inputs' in item['fields']
                for item in unresolved
            )
        )
        self.assertTrue(
            any(
                item['status'] == 'mapped'
                and item['targets']
                == [
                    f'expected.tasks[UUID={consumer["UUID"]}].fields.InputParameters'
                ]
                for item in dispositions(self.source, expected)
            )
        )

    def test_dynamic_parameter_iterator_preserves_verified_indices(
        self,
    ) -> None:
        # A refreshed capture can allocate unrelated executions first.
        source_with_new_ids = deepcopy(self.source)
        execution_ids = structure_executions(source_with_new_ids)
        mlmd = source_with_new_ids['mlmd']
        offset = max(row['id'] for row in mlmd['executions'])
        new_ids = {
            execution_id: execution_id + offset
            for execution_id in (
                execution_ids['loop'],
                execution_ids['first'],
                execution_ids['second'],
            )
        }
        for row in mlmd['executions']:
            row['id'] = new_ids.get(row['id'], row['id'])
        mlmd['executions'].reverse()
        for table in ('associations', 'execution_properties', 'events'):
            for row in mlmd[table]:
                row['execution_id'] = new_ids.get(
                    row['execution_id'], row['execution_id']
                )
                if (
                    table == 'execution_properties'
                    and row['name'] == 'parent_dag_id'
                ):
                    row['int_value'] = new_ids.get(
                        row['int_value'], row['int_value']
                    )
        for items, second_value, second_index, verified in (
            (['one', 'two'], 'two', 1, True),
            ('["one", "two"]', 'two', 1, True),
            (['one', 0], False, 1, False),
            (['one', 'two'], 'two', 2, False),
        ):
            with self.subTest(
                items=items, second_value=second_value, index=second_index
            ):
                source = deepcopy(source_with_new_ids)
                execution_ids = structure_executions(source)
                run = next(
                    row
                    for row in source['kfp']['run_details']
                    if row['DisplayName'] == 'structure'
                )
                spec = yaml.safe_load(run['PipelineSpecManifest'])
                loop = spec['components']['comp-exit-handler-1']['dag'][
                    'tasks'
                ]['for-loop-3']
                iterator = loop['parameterIterator']
                item_key = iterator['itemInput']
                iterator['items'] = {'inputParameter': 'items'}
                loop['inputs'] = {
                    'parameters': {
                        'items': {'runtimeValue': {'constant': items}}
                    }
                }
                run['PipelineSpecManifest'] = yaml.safe_dump(spec)
                props = {
                    (row['execution_id'], row['name']): row
                    for row in source['mlmd']['execution_properties']
                }
                props[execution_ids['loop'], 'inputs']['string_value'] = (
                    encode_parameters({'items': items})
                )
                props[execution_ids['second'], 'inputs']['string_value'] = (
                    encode_parameters({item_key: second_value})
                )
                props[execution_ids['second'], 'iteration_index'][
                    'int_value'
                ] = second_index
                expected, _ = build_expected(source)
                tasks = {
                    row['source']: row['fields'] for row in expected['tasks']
                }
                first = tasks[f'mlmd.executions[id={execution_ids["first"]}]'][
                    'InputParameters'
                ][0]
                self.assertEqual(
                    {
                        'parameterKey': item_key,
                        'value': 'one',
                        'type': 'ITERATOR_INPUT',
                        'producer': {
                            'taskName': 'for-loop-3',
                            'iteration': '0',
                        },
                    },
                    first,
                )
                second = tasks[
                    f'mlmd.executions[id={execution_ids["second"]}]'
                ]['InputParameters'][0]
                want = {'parameterKey': item_key, 'value': second_value}
                if verified:
                    want.update(
                        type='ITERATOR_INPUT',
                        producer={'taskName': 'for-loop-3', 'iteration': '1'},
                    )
                self.assertEqual(want, second)

    def test_forwarded_dag_parameter_requires_a_unique_matching_producer(
        self,
    ) -> None:
        structure = structure_executions(self.source)
        consumer_id = structure['root_consumer']
        dag_id = structure['second_dag']
        leaf_id = structure['second_consumer']
        for case in (
            'matching',
            'wrong-value',
            'wrong-selector',
            'missing-selector',
            'missing-binding-key',
            'missing',
            'ambiguous',
        ):
            with self.subTest(case=case):
                source = deepcopy(self.source)
                mlmd = source['mlmd']
                run = next(
                    row
                    for row in source['kfp']['run_details']
                    if row['DisplayName'] == 'structure'
                )
                spec = yaml.safe_load(run['PipelineSpecManifest'])
                loop_dag = spec['components']['comp-for-loop-3']['dag']
                consumer = deepcopy(spec['root']['dag']['tasks']['consume'])
                producer_binding = {
                    'producerTask': 'release-218-source-inner',
                    'outputParameterKey': 'exported',
                }
                if case == 'missing-binding-key':
                    del producer_binding['outputParameterKey']
                consumer['inputs']['parameters']['value'] = {
                    'taskOutputParameter': producer_binding
                }
                loop_dag['tasks']['consume'] = consumer
                inner = spec['components']['comp-release-218-source-inner']
                selector = {
                    'valueFromParameter': {
                        'producerSubtask': 'consume',
                        'outputParameterKey': 'Output',
                    }
                }
                inner['dag']['outputs'] = {'parameters': {'exported': selector}}
                inner['outputDefinitions'] = {
                    'parameters': {'exported': {'parameterType': 'STRING'}}
                }
                run['PipelineSpecManifest'] = yaml.safe_dump(spec)
                props = {
                    (row['execution_id'], row['name']): row
                    for row in mlmd['execution_properties']
                }
                props[consumer_id, 'parent_dag_id']['int_value'] = structure[
                    'second'
                ]
                value = (
                    'different' if case == 'wrong-value' else 'nested-consumed'
                )
                props[consumer_id, 'inputs']['string_value'] = (
                    encode_parameters({'value': value})
                )
                captured_selector = deepcopy(selector)
                if case == 'wrong-selector':
                    captured_selector['valueFromParameter'][
                        'outputParameterKey'
                    ] = 'other'
                if case != 'missing-selector':
                    mlmd['execution_properties'].append(
                        dict(
                            dict.fromkeys(props[consumer_id, 'inputs']),
                            execution_id=dag_id,
                            name='parameter_producer_task',
                            is_custom_property=1,
                            string_value=encode_parameters(
                                {'exported': json.dumps(captured_selector)}
                            ),
                        )
                    )
                if case == 'missing':
                    mlmd['execution_properties'].remove(
                        props[leaf_id, 'outputs']
                    )
                if case == 'ambiguous':
                    leaf = next(
                        row
                        for row in mlmd['executions']
                        if row['id'] == leaf_id
                    )
                    mlmd['executions'].append(
                        dict(leaf, id=99000, name='other-leaf')
                    )
                    mlmd['execution_properties'].extend(
                        dict(row, execution_id=99000)
                        for (execution_id, _), row in props.items()
                        if execution_id == leaf_id
                    )
                    mlmd['associations'].extend(
                        [
                            dict(row, execution_id=99000)
                            for row in mlmd['associations']
                            if row['execution_id'] == leaf_id
                        ]
                    )
                expected, _ = build_expected(source)
                task = next(
                    row['fields']
                    for row in expected['tasks']
                    if row['source'] == f'mlmd.executions[id={consumer_id}]'
                )
                want = {'parameterKey': 'value', 'value': value}
                if case == 'matching':
                    want.update(
                        type='TASK_OUTPUT_INPUT',
                        producer={'taskName': 'consume'},
                    )
                self.assertEqual([want], task['InputParameters'])

    def test_unverified_input_retains_the_captured_value_and_type(self) -> None:
        value = {'list': ['zero', 0, False, None], 'empty': {}}
        encoded = base64.b64encode(
            ParseDict({'value': value}, Struct()).SerializeToString()
        ).decode('ascii')
        source_parameter = next(
            row
            for row in self.source['mlmd']['execution_properties']
            if row['execution_id'] == 4 and row['name'] == 'inputs'
        )
        source_parameter['string_value'] = f'mlmd-struct::{encoded}'
        expected, _ = build_expected(self.source)
        consumer = next(
            row['fields']
            for row in expected['tasks']
            if row['source'] == 'mlmd.executions[id=4]'
        )
        (entry,) = consumer['InputParameters']
        self.assertEqual({'parameterKey': 'value', 'value': value}, entry)
        self.assertIs(type(entry['value']['list'][1]), float)
        self.assertIs(entry['value']['list'][2], False)
        self.assertTrue(
            any(
                item['status'] == 'mapped_pending_design'
                and item['targets']
                == [
                    f'expected.tasks[UUID={consumer["UUID"]}].fields.InputParameters'
                ]
                for item in dispositions(self.source, expected)
            )
        )

    def test_native_fields_preserve_pods_iterations_cache_links_and_time(
        self,
    ) -> None:
        expected, _ = build_expected(self.source)
        tasks = {row['target_uuid']: row['fields'] for row in expected['tasks']}
        cache_row = next(
            row for row in self.source['kfp']['tasks'] if row['MLMDExecutionID']
        )
        task = tasks[identity('execution', int(cache_row['MLMDExecutionID']))]
        self.assertEqual(cache_row['StartedTimestamp'], task['StartedInSec'])
        self.assertEqual(cache_row['FinishedTimestamp'], task['FinishedInSec'])
        self.assertTrue(task['Pods'][0]['name'])
        self.assertTrue(task['Pods'][0]['uid'])
        self.assertTrue(
            any(
                t.get('TypeAttrs', {}).get('iterationIndex') == '0'
                for t in tasks.values()
            )
        )
        self.assertTrue(
            any(
                t.get('StatusMetadata', {})
                .get('customProperties', {})
                .get('cached_task_id')
                in tasks
                for t in tasks.values()
            )
        )
        source_artifact = self.source['mlmd']['artifacts'][0]
        target = next(
            row['fields']
            for row in expected['artifacts']
            if row['target_uuid'] == identity('artifact', source_artifact['id'])
        )
        self.assertEqual(
            source_artifact['create_time_since_epoch'] // 1000,
            target['CreatedAtInSec'],
        )
        self.assertEqual(
            source_artifact['last_update_time_since_epoch'] // 1000,
            target['LastUpdateInSec'],
        )

    def test_cached_task_link_requires_verified_reuse(self) -> None:
        consumer = 'mlmd.executions[id=6]'
        baseline, _ = build_expected(self.source)
        tasks = {row['source']: row['fields'] for row in baseline['tasks']}
        self.assertNotEqual(
            tasks[consumer]['RunUUID'],
            tasks[self.first_producer_ref]['RunUUID'],
        )
        self.assertEqual(
            identity('execution', self.first_producer),
            tasks[consumer]['StatusMetadata']['customProperties'][
                'cached_task_id'
            ],
        )

        other_pipeline = structure_executions(self.source)['second_consumer']
        for cached_id, state, different_namespace, reason in (
            (str(self.first_producer), 4, False, 'without confirmed reuse'),
            ('invalid', 5, False, 'invalid cached execution ID'),
            ('6', 5, False, 'references itself'),
            ('1', 5, False, 'no retained COMPLETE producer'),
            (str(other_pipeline), 5, False, 'pipeline'),
            ('10', 5, True, 'namespace'),
        ):
            with self.subTest(cached_id=cached_id, state=state):
                source = deepcopy(self.source)
                row = next(
                    row
                    for row in source['mlmd']['executions']
                    if row['id'] == 6
                )
                row['last_known_state'] = state
                prop = next(
                    prop
                    for prop in source['mlmd']['execution_properties']
                    if prop['execution_id'] == 6
                    and prop['name'] == 'cached_execution_id'
                )
                prop['string_value'] = cached_id
                if different_namespace:
                    run = next(
                        run
                        for run in source['kfp']['run_details']
                        if run['DisplayName'] == 'success-long'
                    )
                    run['Namespace'] = 'other-namespace'
                expected, unresolved = build_expected(source)
                projected = next(
                    row['fields']
                    for row in expected['tasks']
                    if row['source'] == consumer
                )
                self.assertEqual(state, projected['State'])
                self.assertNotIn(
                    'cached_task_id',
                    projected.get('StatusMetadata', {}).get(
                        'customProperties', {}
                    ),
                )
                self.assertIn(
                    'execution_properties.cached_execution_id',
                    next(
                        row['fields']
                        for row in unresolved
                        if row['source'] == consumer
                    ),
                )
                self.assertTrue(
                    any(
                        diagnostic['source'] == consumer
                        and diagnostic['severity'] == 'warning'
                        and reason in diagnostic['reason']
                        for diagnostic in expected['diagnostics']
                    )
                )
                self.assertEqual(
                    baseline['artifact_tasks'], expected['artifact_tasks']
                )
                if state == 5:
                    self.assertEqual(
                        tasks[consumer]['StatusMetadata']['customProperties'][
                            'legacy_cache_fingerprint'
                        ],
                        projected['StatusMetadata']['customProperties'][
                            'legacy_cache_fingerprint'
                        ],
                    )

    def test_cache_link_requires_both_execution_namespaces_to_match_runs(
        self,
    ) -> None:
        consumer_id = 6
        consumer_ref = f'mlmd.executions[id={consumer_id}]'
        for execution_id in (self.first_producer, consumer_id):
            for namespace in ('kubeflow', '', '-', None, 'another-namespace'):
                with self.subTest(
                    execution_id=execution_id, namespace=namespace
                ):
                    source = deepcopy(self.source)
                    props = source['mlmd']['execution_properties']
                    prop = next(
                        prop
                        for prop in props
                        if prop['execution_id'] == execution_id
                        and prop['name'] == 'namespace'
                    )
                    if namespace is None:
                        props.remove(prop)
                    else:
                        prop['string_value'] = namespace

                    expected, unresolved = build_expected(source)
                    consumer = next(
                        task['fields']
                        for task in expected['tasks']
                        if task['source'] == consumer_ref
                    )
                    cached_task = consumer['StatusMetadata'][
                        'customProperties'
                    ].get('cached_task_id')
                    if namespace == 'another-namespace':
                        self.assertIsNone(cached_task)
                        self.assertTrue(
                            any(
                                row['source'] == consumer_ref
                                and 'execution_properties.cached_execution_id'
                                in row['fields']
                                for row in unresolved
                            )
                        )
                        self.assertTrue(
                            any(
                                row['source'] == consumer_ref
                                and row['severity'] == 'warning'
                                and f'execution {execution_id}' in row['reason']
                                and 'namespace' in row['reason']
                                for row in expected['diagnostics']
                            )
                        )
                    else:
                        self.assertEqual(
                            identity('execution', self.first_producer),
                            cached_task,
                        )

    def test_standard_and_custom_properties_keep_distinct_source_values(
        self,
    ) -> None:
        baseline, _ = build_expected(self.source)
        for table, owner, owner_id, name in (
            (
                'execution_properties',
                'execution_id',
                self.first_producer,
                'task_name',
            ),
            (
                'artifact_properties',
                'artifact_id',
                self.first_logs,
                'display_name',
            ),
        ):
            for standard_first in (True, False):
                with self.subTest(table=table, standard_first=standard_first):
                    source = deepcopy(self.source)
                    props = source['mlmd'][table]
                    custom = next(
                        prop
                        for prop in props
                        if prop[owner] == owner_id and prop['name'] == name
                    )
                    standard = dict(
                        custom,
                        is_custom_property=0,
                        string_value='standard value',
                    )
                    custom_index = props.index(custom)
                    props.insert(
                        custom_index if standard_first else custom_index + 1,
                        standard,
                    )
                    index = property_index(props, owner)
                    self.assertEqual(
                        custom['string_value'],
                        property_value(index.custom[owner_id], name),
                    )
                    self.assertEqual(
                        standard['string_value'],
                        property_value(index.standard[owner_id], name),
                    )
                    for prop in (standard, custom):
                        with self.assertRaises(AssertionError):
                            property_index([*props, prop], owner)
                    expected, _ = build_expected(source)
                    self.assertEqual(baseline, expected)
                    actual = {
                        row['source']: row
                        for row in dispositions(source, expected)
                    }
                    custom_path = (
                        f'mlmd.{table}[{props.index(custom)}].string_value'
                    )
                    standard_path = (
                        f'mlmd.{table}[{props.index(standard)}].string_value'
                    )
                    self.assertEqual('mapped', actual[custom_path]['status'])
                    self.assertEqual([], actual[standard_path]['targets'])
                    self.assertEqual(
                        'pending_design', actual[standard_path]['status']
                    )

    def test_changed_captured_input_cannot_produce_native_key(self) -> None:
        props = self.source['mlmd']['execution_properties']
        inputs = next(
            row
            for row in props
            if row['execution_id'] == self.first_producer
            and row['name'] == 'inputs'
        )
        changed = ParseDict({'seed': 'changed'}, Struct())
        inputs['string_value'] = (
            'mlmd-struct::'
            + base64.b64encode(changed.SerializeToString()).decode()
        )

        expected, _ = build_expected(self.source, verify_cache=True)
        candidates = {row['source']: row for row in expected['cache_backfill']}
        child = self.first_producer_ref
        self.assertEqual(
            'recomputed KFP 2.18 fingerprint does not match',
            candidates[child]['reason'],
        )
        self.assertNotIn('native_fingerprint', candidates[child])
        self.assertIn('native_fingerprint', candidates['mlmd.executions[id=4]'])
        self.assertNotIn('mlmd.executions[id=6]', candidates)
        tasks = {row['source']: row['fields'] for row in expected['tasks']}
        for execution_id in (self.first_producer, 6):
            fields = tasks[f'mlmd.executions[id={execution_id}]']
            captured = next(
                row['string_value']
                for row in props
                if row['execution_id'] == execution_id
                and row['name'] == 'cache_fingerprint'
            )
            self.assertEqual('', fields['Fingerprint'])
            self.assertEqual(
                captured,
                fields['StatusMetadata']['customProperties'][
                    'legacy_cache_fingerprint'
                ],
            )

    def test_cache_backfill_checks_declared_artifact_outputs(self) -> None:
        for is_list, extra, reason in (
            (False, 'retried', ''),
            (False, 'missing', "producer artifact output 'dataset' is missing"),
            (
                False,
                'different',
                "producer singleton artifact output 'dataset' has multiple artifacts",
            ),
            (
                True,
                'missing',
                "producer artifact list output 'dataset' has no verified members",
            ),
            (True, None, ''),
            (
                True,
                'different',
                "producer artifact list output 'dataset' has unverified order",
            ),
        ):
            with self.subTest(is_list=is_list, evidence=extra):
                source = deepcopy(self.source)
                mlmd = source['mlmd']
                run = next(
                    row
                    for row in source['kfp']['run_details']
                    if row['DisplayName'] == 'success-first'
                )
                if is_list:
                    spec = yaml.safe_load(run['PipelineSpecManifest'])
                    outputs = spec['components']['comp-produce'][
                        'outputDefinitions'
                    ]
                    outputs['artifacts']['dataset']['isArtifactList'] = True
                    run['PipelineSpecManifest'] = yaml.safe_dump(spec)
                dataset_paths = {
                    row['event_id']: row
                    for row in mlmd['event_paths']
                    if row['step_key'] == 'dataset'
                }
                event = next(
                    row
                    for row in mlmd['events']
                    if row['execution_id'] == self.first_producer
                    and row['type'] == 4
                    and row['id'] in dataset_paths
                )
                path = dataset_paths[event['id']]
                expected_links = [f'mlmd.events[id={event["id"]}]']
                if extra == 'retried':
                    uid = self.tag_published_outputs(mlmd, self.first_producer)
                    mlmd['events'].append(
                        dict(event, id=99000, artifact_id=self.first_logs)
                    )
                    mlmd['event_paths'].extend(
                        (
                            dict(path, event_id=99000),
                            dict(path, event_id=99000, step_key='older-' + uid),
                        )
                    )
                elif extra == 'missing':
                    mlmd['events'].remove(event)
                    mlmd['event_paths'].remove(path)
                    expected_links.clear()
                elif extra:
                    artifact_id = next(
                        row['id']
                        for row in mlmd['artifacts']
                        if row['id'] != event['artifact_id']
                    )
                    mlmd['events'].append(
                        dict(event, id=99000, artifact_id=artifact_id)
                    )
                    mlmd['event_paths'].append(dict(path, event_id=99000))
                    expected_links.append('mlmd.events[id=99000]')

                expected, _ = build_expected(source, verify_cache=True)
                candidates = {
                    row['source']: row for row in expected['cache_backfill']
                }
                candidate = candidates[self.first_producer_ref]
                if reason:
                    self.assertEqual(reason, candidate.get('reason'))
                    self.assertNotIn('native_fingerprint', candidate)
                else:
                    self.assertIn('native_fingerprint', candidate)
                self.assertIn(
                    'native_fingerprint', candidates['mlmd.executions[id=10]']
                )
                producer = next(
                    row
                    for row in expected['tasks']
                    if row['source'] == candidate['source']
                )
                self.assertIn(
                    'legacy_cache_fingerprint',
                    producer['fields']['StatusMetadata']['customProperties'],
                )
                self.assertCountEqual(
                    expected_links,
                    [
                        row['source']
                        for row in expected['artifact_tasks']
                        if row['fields']['TaskID'] == producer['target_uuid']
                        and row['fields']['ArtifactKey'] == 'dataset'
                    ],
                )

    def tag_published_outputs(self, mlmd: dict, execution_id: int) -> str:
        props = mlmd['execution_properties']
        pod_uid = next(
            row
            for row in props
            if row['execution_id'] == execution_id and row['name'] == 'pod_uid'
        )
        uid = pod_uid['string_value']
        props.append(dict(pod_uid, name='output_artifact_pod_uid'))
        output_ids = {
            event['id']
            for event in mlmd['events']
            if event['execution_id'] == execution_id and event['type'] == 4
        }
        paths = mlmd['event_paths']
        paths.extend(
            [
                dict(path, step_key=uid)
                for path in paths
                if path['event_id'] in output_ids
            ]
        )
        return uid

    def test_event_paths_keep_dump_step_order(self) -> None:
        dump = (
            Path(__file__).resolve().parents[1]
            / 'testdata'
            / 'release_218'
            / 'source.sql'
        )
        original = "INSERT INTO `EventPath` VALUES (1,0,NULL,'dataset');"
        tagged = "INSERT INTO `EventPath` VALUES (1,0,NULL,'dataset'),(1,0,NULL,'aaa-pod');"
        with tempfile.TemporaryDirectory() as directory:
            fixture_dir = Path(directory)
            (fixture_dir / 'source.sql').write_text(
                dump.read_text().replace(original, tagged, 1)
            )
            with patch('build_migration_fixture.FIXTURE_DIR', fixture_dir):
                projected = source_from_sql()
        self.assertEqual(
            ['dataset', 'aaa-pod'],
            [
                path['step_key']
                for path in projected['mlmd']['event_paths']
                if path['event_id'] == 1
            ],
        )

    def test_cache_request_accepts_a_task_without_artifact_outputs(
        self,
    ) -> None:
        for publish_logs in (False, True):
            with self.subTest(publish_logs=publish_logs):
                request, reason = cache_fingerprint_request(
                    task={'Type': 2},
                    spec={
                        'pipelineInfo': {'name': 'test'},
                        'deploymentSpec': {
                            'executors': {
                                'exec': {'container': {'image': 'test'}}
                            }
                        },
                    },
                    spec_task={'cachingOptions': {'enableCache': True}},
                    component={'executorLabel': 'exec'},
                    props={
                        'inputs': {'kind': 'string', 'value': 'mlmd-struct::'}
                    },
                    links=[],
                    artifact_ids={},
                    workspace_artifacts=set(),
                    publish_logs=publish_logs,
                )
                if publish_logs:
                    self.assertEqual(
                        "producer artifact output 'executor-logs' is missing",
                        reason,
                    )
                    self.assertEqual({}, request)
                else:
                    self.assertEqual('', reason)
                    self.assertEqual(
                        {}, request['native']['outputs']['artifacts']
                    )

    def test_cache_driver_config_is_scoped_to_the_execution(self) -> None:
        structure = structure_executions(self.source)
        for run_name, parent_id, config in (
            ('success-first', '1', '{}'),
            (
                'success-long',
                '9',
                '{"nodeSelector":{"labels":{"pool":"batch"}}}',
            ),
            ('success-sparse', '1000', '{"pvcMount":[]}'),
            ('success-optional', '13', '{"pvc_mount":[]}'),
            (
                'structure',
                str(structure['second_dag']),
                '{"pvcMount":[{"constant":"fixture-pvc"}]}',
            ),
        ):
            run = next(
                row
                for row in self.source['kfp']['run_details']
                if row['DisplayName'] == run_name
            )
            workflow = yaml.safe_load(run['WorkflowRuntimeManifest'])
            driver = next(
                node
                for node in workflow['status']['nodes'].values()
                if node.get('templateName') == 'system-container-driver'
                and node.get('type') == 'Pod'
                and node['phase'] == 'Succeeded'
                and {'task-name': 'consume', 'parent-dag-id': parent_id}.items()
                <= {
                    param['name']: param.get('value')
                    for param in node['inputs']['parameters']
                }.items()
            )
            config_param = next(
                param
                for param in driver['inputs']['parameters']
                if param['name'] == 'kubernetes-config'
            )
            config_param['value'] = config
            run['WorkflowRuntimeManifest'] = yaml.safe_dump(workflow)

        expected, _ = build_expected(self.source, verify_cache=True)
        candidates = {row['source']: row for row in expected['cache_backfill']}
        for execution_id in (
            self.first_producer,
            4,
            12,
            17,
            structure['first_consumer'],
            structure['root_consumer'],
            1003,
        ):
            with self.subTest(execution_id=execution_id):
                self.assertIn(
                    'native_fingerprint',
                    candidates[f'mlmd.executions[id={execution_id}]'],
                )
        blocked = candidates[
            f'mlmd.executions[id={structure["second_consumer"]}]'
        ]
        self.assertNotIn('native_fingerprint', blocked)
        self.assertEqual(
            'Kubernetes driver configuration is unverified', blocked['reason']
        )

    def test_cache_driver_config_matches_launcher_execution_id(self) -> None:
        run = next(
            row
            for row in self.source['kfp']['run_details']
            if row['DisplayName'] == 'success-first'
        )
        workflow = yaml.safe_load(run['WorkflowRuntimeManifest'])
        nodes = workflow['status']['nodes']
        drivers = {
            node['displayName']: node
            for node in nodes.values()
            if node.get('templateName') == 'system-container-driver'
            and node.get('type') == 'Pod'
        }

        def change_launcher_id(node: dict, execution_id: str | None) -> None:
            output = next(
                param
                for param in node['outputs']['parameters']
                if param['name'] == 'pod-spec-patch'
            )
            patch = json.loads(output['value'])
            main = next(
                container
                for container in patch['containers']
                if container['name'] == 'main'
            )
            command = main['command']
            index = command.index('--execution_id')
            if execution_id is None:
                del command[index : index + 2]
            else:
                command[index + 1] = execution_id
            command.extend(['--execution_id', '9999'])
            output['value'] = json.dumps(patch)

        producer = drivers['produce-driver(0)']
        other = deepcopy(producer)
        change_launcher_id(producer, str(self.first_producer))
        change_launcher_id(other, '2002')
        config = next(
            param
            for param in other['inputs']['parameters']
            if param['name'] == 'kubernetes-config'
        )
        config['value'] = '{"pvcMount":[{"constant":"fixture-pvc"}]}'
        nodes['other-execution'] = other
        change_launcher_id(drivers['consume-driver(0)'], None)
        run['WorkflowRuntimeManifest'] = yaml.safe_dump(workflow)

        expected, _ = build_expected(self.source, verify_cache=True)
        candidates = {row['source']: row for row in expected['cache_backfill']}
        self.assertIn('native_fingerprint', candidates[self.first_producer_ref])
        consumer = candidates['mlmd.executions[id=4]']
        self.assertNotIn('native_fingerprint', consumer)
        self.assertEqual(
            'Kubernetes driver configuration is unverified', consumer['reason']
        )

    def test_joined_cache_fields_point_to_the_native_execution_task(
        self,
    ) -> None:
        expected, _ = build_expected(self.source)
        by_field = {
            item['source']: item for item in dispositions(self.source, expected)
        }
        mapped_fields = {
            'RunUUID': 'RunUUID',
            'Namespace': 'Namespace',
            'Fingerprint': LEGACY_FINGERPRINT_FIELD,
            'CreatedTimestamp': 'CreatedAtInSec',
            'StartedTimestamp': 'StartedInSec',
            'FinishedTimestamp': 'FinishedInSec',
        }
        cache_rows = [
            row for row in self.source['kfp']['tasks'] if row['MLMDExecutionID']
        ]
        self.assertEqual(20, len(cache_rows))
        for row in cache_rows:
            row_path = f'kfp.tasks[{row["UUID"]}]'
            source_ref = f'kfp.tasks[UUID={row["UUID"]}]'
            target_id = identity('execution', int(row['MLMDExecutionID']))
            targets = {
                field: f'expected.old_task_aliases[source={source_ref}].target_uuid'
                for field in ('UUID', 'MLMDExecutionID')
            }
            targets.update(
                {
                    field: f'expected.tasks[UUID={target_id}].fields.{target_field}'
                    for field, target_field in mapped_fields.items()
                }
            )
            for field, target in targets.items():
                with self.subTest(row=row_path, field=field):
                    item = by_field[f'{row_path}.{field}']
                    self.assertEqual('mapped', item['status'])
                    self.assertEqual([target], item['targets'])

    def test_conflicting_cache_namespace_skips_only_the_legacy_row(
        self,
    ) -> None:
        rows = self.source['kfp']['tasks']
        producer = next(
            row
            for row in rows
            if row['MLMDExecutionID'] == str(self.first_producer)
        )
        consumer = next(row for row in rows if row['MLMDExecutionID'] == '4')

        def update_row(row: dict, **fields: str) -> None:
            payload = json.loads(row['Payload'])
            row.update(fields)
            payload.update(fields)
            row['Payload'] = json.dumps(payload)

        update_row(
            producer, Namespace='other-namespace', PodName='foreign-cache-pod'
        )
        duplicate = deepcopy(consumer)
        update_row(
            duplicate, UUID='foreign-duplicate', Namespace='other-namespace'
        )
        rows.append(duplicate)
        update_row(consumer, Namespace='-')

        expected, _ = build_expected(self.source, verify_cache=True)
        aliases = {row['source'] for row in expected['old_task_aliases']}
        self.assertIn(f'kfp.tasks[UUID={consumer["UUID"]}]', aliases)
        skips = {row['source']: row['reason'] for row in expected['skips']}
        for row in (producer, duplicate):
            ref = f'kfp.tasks[UUID={row["UUID"]}]'
            self.assertNotIn(ref, aliases)
            self.assertIn('other-namespace', skips[ref])
            self.assertIn('kubeflow', skips[ref])

        tasks = {row['source']: row['fields'] for row in expected['tasks']}
        task = tasks[self.first_producer_ref]
        execution = next(
            row
            for row in self.source['mlmd']['executions']
            if row['id'] == self.first_producer
        )
        self.assertEqual('kubeflow', task['Namespace'])
        self.assertEqual(
            execution['create_time_since_epoch'] // 1000, task['CreatedAtInSec']
        )
        self.assertEqual(0, task['StartedInSec'])
        self.assertEqual(0, task['FinishedInSec'])
        self.assertNotEqual('foreign-cache-pod', task['Pods'][0]['name'])
        self.assertEqual(
            producer['Fingerprint'],
            task['StatusMetadata']['customProperties'][
                'legacy_cache_fingerprint'
            ],
        )
        candidates = {row['source']: row for row in expected['cache_backfill']}
        self.assertNotIn(
            'native_fingerprint', candidates[self.first_producer_ref]
        )
        self.assertIn('native_fingerprint', candidates['mlmd.executions[id=4]'])
        by_field = {
            row['source']: row for row in dispositions(self.source, expected)
        }
        field = by_field[f'kfp.tasks[{producer["UUID"]}].StartedTimestamp']
        self.assertEqual('skip', field['status'])
        self.assertEqual([], field['targets'])

    def test_linked_cache_pod_name_wins_over_a_different_mlmd_pod(self) -> None:
        cache_row = next(
            row for row in self.source['kfp']['tasks'] if row['MLMDExecutionID']
        )
        cache_row['PodName'] = 'legacy-reported-pod'
        payload = json.loads(cache_row['Payload'])
        payload['PodName'] = cache_row['PodName']
        cache_row['Payload'] = json.dumps(payload)

        expected, _ = build_expected(self.source)
        execution_id = int(cache_row['MLMDExecutionID'])
        task = next(
            row['fields']
            for row in expected['tasks']
            if row['target_uuid'] == identity('execution', execution_id)
        )
        self.assertEqual([{'name': 'legacy-reported-pod'}], task['Pods'])
        pod_source = f'kfp.tasks[{cache_row["UUID"]}].PodName'
        mapping = next(
            row
            for row in dispositions(self.source, expected)
            if row['source'] == pod_source
        )
        self.assertEqual('mapped', mapping['status'])
        self.assertEqual(
            [f'expected.tasks[UUID={task["UUID"]}].fields.Pods[0].name'],
            mapping['targets'],
        )

    def test_ambiguous_cache_pod_name_is_not_credited_to_legacy_rows(
        self,
    ) -> None:
        cache_row = next(
            row
            for row in self.source['kfp']['tasks']
            if row['MLMDExecutionID'] == str(self.first_producer)
        )
        baseline, _ = build_expected(self.source)
        task = next(
            row['fields']
            for row in baseline['tasks']
            if row['source'] == self.first_producer_ref
        )
        pod_name = task['Pods'][0]['name']
        duplicate = dict(cache_row, UUID='duplicate-cache-row')
        self.source['kfp']['tasks'].append(duplicate)
        for row in (cache_row, duplicate):
            payload = json.loads(row['Payload'])
            payload.update(UUID=row['UUID'], PodName=pod_name)
            row.update(PodName=pod_name, Payload=json.dumps(payload))

        expected, _ = build_expected(self.source)
        projected = next(
            row['fields']
            for row in expected['tasks']
            if row['source'] == self.first_producer_ref
        )
        self.assertEqual(pod_name, projected['Pods'][0]['name'])
        by_field = {
            item['source']: item for item in dispositions(self.source, expected)
        }
        for row in (cache_row, duplicate):
            self.assertEqual(
                [], by_field[f'kfp.tasks[{row["UUID"]}].PodName']['targets']
            )

    def test_stale_nested_dags_use_complete_terminal_children(self) -> None:
        expected, _ = build_expected(self.source)
        states = {
            row['source']: row['fields']['State'] for row in expected['tasks']
        }
        for execution_id, state in (
            (1005, 2),
            (1007, 3),
            (1025, 5),
            (1026, 5),
            (1027, 5),
            (1028, 5),
        ):
            self.assertEqual(
                state, states[f'mlmd.executions[id={execution_id}]']
            )

        child = next(
            row
            for row in self.source['mlmd']['executions']
            if row['id'] == 1029
        )
        for state in (0, 2):
            child['last_known_state'] = state
            expected, _ = build_expected(self.source)
            states = {
                row['source']: row['fields']['State']
                for row in expected['tasks']
            }
            self.assertEqual(1, states['mlmd.executions[id=1026]'])
            self.assertEqual(1, states['mlmd.executions[id=1025]'])

    def test_root_finish_time_provenance_tracks_the_selected_source(
        self,
    ) -> None:
        run = next(
            row
            for row in self.source['kfp']['run_details']
            if row['DisplayName'] == 'success-first'
        )
        run_id = run['UUID']
        root = next(
            row
            for row in self.source['mlmd']['executions']
            if row['name'] == f'run/{run_id}'
        )
        cache_row = next(
            row
            for row in self.source['kfp']['tasks']
            if row['MLMDExecutionID'] and row['RunUUID'] == run_id
        )
        cache_row['MLMDExecutionID'] = str(root['id'])
        payload = json.loads(cache_row['Payload'])
        payload['MLMDExecutionID'] = cache_row['MLMDExecutionID']
        finish_time = run['FinishedAtInSec']
        root_id = identity('execution', root['id'])
        target = f'expected.tasks[UUID={root_id}].fields.FinishedInSec'
        run_source = f'kfp.run_details[{run_id}].FinishedAtInSec'
        cache_source = f'kfp.tasks[{cache_row["UUID"]}].FinishedTimestamp'

        for cache_finish, selected_source in (
            (finish_time, cache_source),
            (0, run_source),
        ):
            with self.subTest(cache_finish=cache_finish):
                cache_row['FinishedTimestamp'] = cache_finish
                payload['FinishedTimestamp'] = cache_finish
                cache_row['Payload'] = json.dumps(payload)
                expected, _ = build_expected(self.source)
                task = next(
                    row['fields']
                    for row in expected['tasks']
                    if row['target_uuid'] == root_id
                )
                self.assertEqual(finish_time, task['FinishedInSec'])
                self.assertEqual(
                    [selected_source],
                    [
                        row['source']
                        for row in dispositions(self.source, expected)
                        if target in row['targets']
                    ],
                )

    def test_workflow_reports_are_skipped_and_saved_manifests_are_preserved(
        self,
    ) -> None:
        expected, _ = build_expected(self.source)
        reports = {
            f'kfp.tasks[UUID={row["UUID"]}]'
            for row in self.source['kfp']['tasks']
            if not row['MLMDExecutionID']
        }
        self.assertEqual(359, len(reports))
        self.assertEqual(
            reports,
            {
                row['source']
                for row in expected['skips']
                if row['source'].startswith('kfp.tasks[')
            },
        )
        self.assertEqual(
            {
                f'mlmd.executions[id={row["id"]}]'
                for row in self.source['mlmd']['executions']
            },
            {row['source'] for row in expected['tasks']},
        )
        self.assertEqual(
            {
                row['UUID']: row['WorkflowRuntimeManifest']
                for row in self.source['kfp']['run_details']
            },
            {
                row['fields']['UUID']: row['fields']['WorkflowRuntimeManifest']
                for row in expected['run_details']
            },
        )

    def test_orphaned_run_context_is_skipped(self) -> None:
        types = {row['id']: row['name'] for row in self.source['mlmd']['types']}
        context = next(
            row
            for row in self.source['mlmd']['contexts']
            if types[row['type_id']] == 'system.PipelineRun'
        )
        context['name'] = 'missing-run'
        expected, _ = build_expected(self.source)
        skipped = {row['source']: row for row in expected['skips']}
        self.assertIn(f'mlmd.contexts[id={context["id"]}]', skipped)
        associated = [
            row['execution_id']
            for row in self.source['mlmd']['associations']
            if row['context_id'] == context['id']
        ]
        for execution_id in associated:
            self.assertIn(f'mlmd.executions[id={execution_id}]', skipped)
        self.assertTrue(
            all(
                row['severity'] == 'warning'
                for row in skipped.values()
                if row['source'].startswith('mlmd.')
            )
        )
        fields = dispositions(self.source, expected)
        for table in (
            'contexts',
            'context_properties',
            'associations',
            'attributions',
            'parent_contexts',
            'executions',
        ):
            self.assertTrue(
                any(
                    row['status'] == 'skip'
                    and row['source'].startswith(f'mlmd.{table}[')
                    for row in fields
                ),
                table,
            )

    def test_missing_parent_skips_child_and_dependent_event(self) -> None:
        parent = next(
            row
            for row in self.source['mlmd']['execution_properties']
            if row['name'] == 'parent_dag_id'
            and any(
                event['execution_id'] == row['execution_id']
                for event in self.source['mlmd']['events']
            )
        )
        parent['int_value'] = 999999
        expected, _ = build_expected(self.source)
        skipped = {row['source']: row for row in expected['skips']}
        child = f'mlmd.executions[id={parent["execution_id"]}]'
        self.assertIn(child, skipped)
        self.assertEqual('error', skipped[child]['severity'])
        self.assertFalse(
            any(row['source'] == child for row in expected['tasks'])
        )
        for event in self.source['mlmd']['events']:
            if event['execution_id'] == parent['execution_id']:
                event_skip = skipped[f'mlmd.events[id={event["id"]}]']
                self.assertEqual('error', event_skip['severity'])
        self.assertTrue(
            any(
                row['status'] == 'skip'
                and row['source'].startswith('mlmd.execution_properties[')
                for row in dispositions(self.source, expected)
            )
        )

    def test_condition_type_uses_the_verified_parent(self) -> None:
        structure = structure_executions(self.source)
        root_id = structure['root']
        branch_id = structure['second']
        child_id = structure['second_dag']
        for name, parent_id, parent_name, root_name, want_type in (
            ('condition-42', root_id, None, None, 4),
            ('condition-custom', root_id, None, None, 8),
            ('condition-42-extra', root_id, None, None, 8),
            ('condition-42', branch_id, None, None, 8),
            ('condition-custom', branch_id, 'condition-branches-1', None, 4),
            ('ordinary-component', branch_id, 'condition-branches-1', None, 8),
            ('condition-42', root_id, None, 'unverified-root', 8),
            ('condition-42', 1, None, None, 8),
        ):
            with self.subTest(
                name=name,
                parent=parent_id,
                parent_name=parent_name,
                root=root_name,
            ):
                source = deepcopy(self.source)
                mlmd = source['mlmd']
                props = {
                    (row['execution_id'], row['name']): row
                    for row in mlmd['execution_properties']
                }
                props[child_id, 'task_name']['string_value'] = name
                props[child_id, 'parent_dag_id']['int_value'] = parent_id
                if parent_name:
                    props[parent_id, 'task_name']['string_value'] = parent_name
                if root_name:
                    root = next(
                        row
                        for row in mlmd['executions']
                        if row['id'] == root_id
                    )
                    root['name'] = root_name
                # The child can be projected before its parent.
                mlmd['executions'].reverse()
                expected, _ = build_expected(source)
                tasks = {
                    row['source']: row['fields'] for row in expected['tasks']
                }
                child = tasks[f'mlmd.executions[id={child_id}]']
                self.assertEqual(want_type, child['Type'])
                self.assertEqual(
                    None
                    if parent_id == 1
                    else identity('execution', parent_id),
                    child['ParentTaskUUID'],
                )
                if parent_name:
                    self.assertEqual(
                        3, tasks[f'mlmd.executions[id={parent_id}]']['Type']
                    )

    def test_exit_handler_markers_and_prefixes(self) -> None:
        structure = structure_executions(self.source)
        dag_id = structure['second_dag']
        for execution_id, name, marker, value_field, value, want_type in (
            (dag_id, 'custom-exit', 'is_exit_handler', 'bool_value', 1, 6),
            (dag_id, 'custom-exit', 'exit_handler', 'string_value', 'true', 6),
            (dag_id, 'custom-exit', 'is_exit_handler', 'bool_value', 0, 8),
            (dag_id, 'custom-exit', 'is_exit_handler', 'int_value', 1, 8),
            (dag_id, 'on-exit-custom', None, None, None, 6),
            (dag_id, 'onexit-custom', None, None, None, 6),
            (
                structure['loop'],
                'condition-branches-custom',
                'is_exit_handler',
                'bool_value',
                1,
                6,
            ),
            (
                structure['loop'],
                'for-loop-3',
                'exit_handler',
                'string_value',
                'false',
                5,
            ),
            (
                structure['second_consumer'],
                'exit-handler-runtime',
                'is_exit_handler',
                'bool_value',
                1,
                2,
            ),
            (
                structure['importer'],
                'exit-handler-importer',
                'is_exit_handler',
                'bool_value',
                1,
                7,
            ),
        ):
            with self.subTest(
                execution=execution_id, name=name, marker=marker, value=value
            ):
                source = deepcopy(self.source)
                props = source['mlmd']['execution_properties']
                task_name = next(
                    row
                    for row in props
                    if row['execution_id'] == execution_id
                    and row['name'] == 'task_name'
                )
                task_name['string_value'] = name
                if marker:
                    prop = dict.fromkeys(task_name)
                    prop.update(
                        execution_id=execution_id,
                        name=marker,
                        is_custom_property=1,
                    )
                    prop[value_field] = value
                    props.append(prop)
                expected, _ = build_expected(source)
                task = next(
                    row['fields']
                    for row in expected['tasks']
                    if row['source'] == f'mlmd.executions[id={execution_id}]'
                )
                self.assertEqual(want_type, task['Type'])

    def test_same_run_container_cannot_parent_a_task(self) -> None:
        structure = structure_executions(self.source)
        dag_id = structure['second_dag']
        leaf_id = structure['second_consumer']
        invalid_parent = structure['root_consumer']
        mlmd = self.source['mlmd']
        parent = next(
            row
            for row in mlmd['execution_properties']
            if row['execution_id'] == dag_id and row['name'] == 'parent_dag_id'
        )
        parent['int_value'] = invalid_parent
        expected, _ = build_expected(self.source)
        tasks = {row['source'] for row in expected['tasks']}
        skips = {row['source']: row for row in expected['skips']}
        self.assertIn(f'mlmd.executions[id={invalid_parent}]', tasks)
        for execution_id, reason in (
            (
                dag_id,
                f'parent execution:{invalid_parent} must be a DAG execution',
            ),
            (leaf_id, f'parent execution:{dag_id} was skipped'),
        ):
            ref = f'mlmd.executions[id={execution_id}]'
            self.assertNotIn(ref, tasks)
            self.assertEqual(reason, skips[ref]['reason'])
            self.assertEqual('error', skips[ref]['severity'])
        dependent_events = [
            row for row in mlmd['events'] if row['execution_id'] == leaf_id
        ]
        self.assertTrue(dependent_events)
        for event in dependent_events:
            ref = f'mlmd.events[id={event["id"]}]'
            self.assertEqual('error', skips[ref]['severity'])
            self.assertEqual(
                'dependent execution or artifact was skipped',
                skips[ref]['reason'],
            )

    def test_cross_run_parent_keeps_child_and_artifact_lineage(self) -> None:
        baseline, _ = build_expected(self.source)
        mlmd = self.source['mlmd']
        tasks = {row['target_uuid']: row['fields'] for row in baseline['tasks']}
        for child_id in (
            self.first_producer,
            4,
        ):  # The dataset producer and consumer.
            with self.subTest(child_id=child_id):
                child = identity('execution', child_id)
                foreign_parent = 5
                parent_link = next(
                    row
                    for row in mlmd['execution_properties']
                    if row['execution_id'] == child_id
                    and row['name'] == 'parent_dag_id'
                )
                previous = parent_link['int_value']
                parent_link['int_value'] = foreign_parent
                try:
                    self.assertNotEqual(
                        tasks[child]['RunUUID'],
                        tasks[identity('execution', foreign_parent)]['RunUUID'],
                    )
                    with self.assertLogs(
                        'build_migration_fixture', level='WARNING'
                    ) as logs:
                        expected, _ = build_expected(self.source)
                    self.assertEqual(
                        [
                            f'mlmd.executions[id={child_id}]: ignored cross-run parent execution:{foreign_parent}'
                        ],
                        [record.getMessage() for record in logs.records],
                    )
                    actual = {
                        row['target_uuid']: row['fields']
                        for row in expected['tasks']
                    }
                    self.assertIn(child, actual)
                    self.assertEqual(
                        tasks[child]['RunUUID'], actual[child]['RunUUID']
                    )
                    self.assertEqual(
                        tasks[child]['Type'], actual[child]['Type']
                    )
                    self.assertIsNone(actual[child]['ParentTaskUUID'])
                    self.assertEqual(
                        baseline['artifact_tasks'], expected['artifact_tasks']
                    )
                    consumer = identity('execution', 4)
                    self.assertEqual(
                        tasks[consumer]['InputParameters'],
                        actual[consumer]['InputParameters'],
                    )
                    self.assertIn(
                        {
                            'source': f'mlmd.executions[id={child_id}]',
                            'reason': f'ignored cross-run parent execution:{foreign_parent}',
                            'severity': 'warning',
                        },
                        expected['diagnostics'],
                    )
                    self.assertFalse(
                        any(
                            row['source'] == f'mlmd.executions[id={child_id}]'
                            for row in expected['skips']
                        )
                    )
                    fields = {
                        row['source']: row
                        for row in dispositions(self.source, expected)
                    }
                    index = mlmd['execution_properties'].index(parent_link)
                    disposition = fields[
                        f'mlmd.execution_properties[{index}].int_value'
                    ]
                    self.assertEqual('lookup_only', disposition['status'])
                    self.assertEqual([], disposition['targets'])
                    self.assertIn('cross-run parent', disposition['reason'])
                finally:
                    parent_link['int_value'] = previous

    def test_cross_run_parent_does_not_turn_nested_dag_into_root(self) -> None:
        baseline, _ = build_expected(self.source)
        nested = next(
            row['fields']
            for row in baseline['tasks']
            if row['fields']['Type'] == 8
        )
        mlmd = self.source['mlmd']
        execution_id = next(
            row['id']
            for row in mlmd['executions']
            if identity('execution', row['id']) == nested['UUID']
        )
        parent_link = next(
            row
            for row in mlmd['execution_properties']
            if row['execution_id'] == execution_id
            and row['name'] == 'parent_dag_id'
        )
        foreign_run = next(
            row['fields']['RunUUID']
            for row in baseline['tasks']
            if row['fields']['Type'] == 1
            and row['fields']['RunUUID'] != nested['RunUUID']
        )
        foreign_root = next(
            row['id']
            for row in mlmd['executions']
            if row['name'] == f'run/{foreign_run}'
        )
        parent_link['int_value'] = foreign_root
        with self.assertLogs('build_migration_fixture', level='WARNING'):
            expected, _ = build_expected(self.source)
        tasks = {row['target_uuid']: row['fields'] for row in expected['tasks']}
        self.assertIn(nested['UUID'], tasks)
        self.assertEqual(8, tasks[nested['UUID']]['Type'])
        self.assertIsNone(tasks[nested['UUID']]['ParentTaskUUID'])

    def test_cross_run_parent_leaves_ambiguous_artifact_scope_unverified(
        self,
    ) -> None:
        baseline, _ = build_expected(self.source)
        child_id = identity('execution', self.first_producer)
        child = next(
            row['fields']
            for row in baseline['tasks']
            if row['target_uuid'] == child_id
        )
        run_id = child['RunUUID']
        run = next(
            row
            for row in self.source['kfp']['run_details']
            if row['UUID'] == run_id
        )
        spec = yaml.safe_load(run['PipelineSpecManifest'])
        root_tasks = spec['root']['dag']['tasks']
        spec['components']['other-dag'] = {
            'dag': {'tasks': {child['Name']: root_tasks[child['Name']]}}
        }
        root_tasks['other'] = {'componentRef': {'name': 'other-dag'}}
        run['PipelineSpecManifest'] = yaml.safe_dump(spec)
        parent = next(
            row
            for row in self.source['mlmd']['execution_properties']
            if row['execution_id'] == self.first_producer
            and row['name'] == 'parent_dag_id'
        )
        parent['int_value'] = 5
        with self.assertLogs('build_migration_fixture', level='WARNING'):
            expected, _ = build_expected(self.source)

        def direct_links(projection: dict) -> list:
            return [
                row
                for row in projection['artifact_tasks']
                if row['fields']['TaskID'] == child_id
            ]

        self.assertEqual(direct_links(baseline), direct_links(expected))
        downstream = next(
            row['source']
            for row in baseline['artifact_tasks']
            if row['fields']['RunUUID'] == run_id and row['fields']['Type'] == 2
        )
        self.assertNotIn(
            downstream, {row['source'] for row in expected['artifact_tasks']}
        )
        self.assertIn(
            (downstream, 'artifact input has no verified upstream output'),
            {(row['source'], row['reason']) for row in expected['skips']},
        )

    def test_detached_nested_dag_cannot_borrow_root_bindings(self) -> None:
        mlmd = self.source['mlmd']
        run = next(
            row
            for row in self.source['kfp']['run_details']
            if row['DisplayName'] == 'success-first'
        )
        root = next(
            row
            for row in mlmd['executions']
            if row['name'] == f'run/{run["UUID"]}'
        )
        spec = yaml.safe_load(run['PipelineSpecManifest'])
        root_tasks = spec['root']['dag']['tasks']
        name = 'nested-audit'
        binding = {'componentRef': {'name': 'comp-nested-audit'}}
        root_tasks[name] = binding
        root_tasks['wrapper-audit'] = {
            'componentRef': {'name': 'comp-wrapper-audit'}
        }
        spec['components']['comp-wrapper-audit'] = {
            'dag': {'tasks': {name: binding}}
        }
        nested_tasks = deepcopy(
            {key: root_tasks[key] for key in ('produce', 'consume')}
        )
        nested_tasks['consume']['inputs']['artifacts']['dataset'] = {
            'componentInputArtifact': 'dataset'
        }
        spec['components']['comp-nested-audit'] = {
            'dag': {'tasks': nested_tasks}
        }
        run['PipelineSpecManifest'] = yaml.safe_dump(spec)

        nested_id = max(row['id'] for row in mlmd['executions']) + 1
        mlmd['executions'].append({**root, 'id': nested_id, 'name': name})
        root_associations = [
            row
            for row in mlmd['associations']
            if row['execution_id'] == root['id']
        ]
        mlmd['associations'].extend(
            {**row, 'execution_id': nested_id} for row in root_associations
        )
        parent_links = [
            row
            for row in mlmd['execution_properties']
            if row['execution_id'] in (self.first_producer, 4)
            and row['name'] == 'parent_dag_id'
        ]
        new_parent = {
            **parent_links[0],
            'execution_id': nested_id,
            'int_value': root['id'],
        }
        mlmd['execution_properties'].extend(
            [
                new_parent,
                {
                    **new_parent,
                    'name': 'task_name',
                    'int_value': None,
                    'string_value': name,
                },
            ]
        )
        for parent in parent_links:
            parent['int_value'] = nested_id

        before, _ = build_expected(self.source)
        dataset_input = next(
            row
            for row in mlmd['events']
            if row['execution_id'] == 4 and row['type'] == 3
        )
        ref = f'mlmd.events[id={dataset_input["id"]}]'
        self.assertIn(ref, {row['source'] for row in before['skips']})

        new_parent['int_value'] = 5
        with self.assertLogs('build_migration_fixture', level='WARNING'):
            expected, _ = build_expected(self.source)
        self.assertEqual(before['artifact_tasks'], expected['artifact_tasks'])
        self.assertIn(
            (ref, 'artifact input has no verified upstream output'),
            {(row['source'], row['reason']) for row in expected['skips']},
        )
        consumer = next(
            row['fields']
            for row in expected['tasks']
            if row['target_uuid'] == identity('execution', 4)
        )
        self.assertEqual(
            [{'parameterKey': 'value', 'value': 'fixture-produced'}],
            consumer['InputParameters'],
        )

    def test_named_artifact_input_links_to_producer_output(self) -> None:
        mlmd = self.source['mlmd']
        run = next(
            row
            for row in self.source['kfp']['run_details']
            if row['DisplayName'] == 'success-first'
        )
        baseline, _ = build_expected(self.source)
        task_ids = {
            row['fields']['Name']: row['target_uuid']
            for row in baseline['tasks']
            if row['fields']['RunUUID'] == run['UUID']
        }
        producer_id, consumer_id = (
            next(
                row['id']
                for row in mlmd['executions']
                if identity('execution', row['id']) == task_ids[name]
            )
            for name in ('produce', 'consume')
        )
        paths = mlmd['event_paths']
        dataset_event_ids = {
            row['event_id'] for row in paths if row['step_key'] == 'dataset'
        }
        output = next(
            row
            for row in mlmd['events']
            if row['execution_id'] == producer_id
            and row['type'] == 4
            and row['id'] in dataset_event_ids
        )
        input_event = next(
            (
                row
                for row in mlmd['events']
                if row['execution_id'] == consumer_id
                and row['type'] == 3
                and row['artifact_id'] == output['artifact_id']
            ),
            None,
        )
        if input_event is None:
            input_event = {
                **output,
                'id': max(row['id'] for row in mlmd['events']) + 1,
                'execution_id': consumer_id,
                'type': 3,
            }
            mlmd['events'].append(input_event)
            output_path = next(
                row for row in paths if row['event_id'] == output['id']
            )
            paths.append({**output_path, 'event_id': input_event['id']})
        spec = yaml.safe_load(run['PipelineSpecManifest'])
        spec['root']['dag']['tasks']['consume']['inputs'].setdefault(
            'artifacts', {}
        )['dataset'] = {
            'taskOutputArtifact': {
                'producerTask': 'produce',
                'outputArtifactKey': 'dataset',
            }
        }
        run['PipelineSpecManifest'] = yaml.safe_dump(spec)
        expected, _ = build_expected(self.source)
        links = {
            row['source']: row['fields'] for row in expected['artifact_tasks']
        }
        source_link = links[f'mlmd.events[id={output["id"]}]']
        input_link = links[f'mlmd.events[id={input_event["id"]}]']
        self.assertEqual(9, source_link['Type'])
        self.assertEqual(2, input_link['Type'])
        self.assertEqual('dataset', input_link['ArtifactKey'])
        self.assertEqual(task_ids['consume'], input_link['TaskID'])
        self.assertEqual(source_link['ArtifactID'], input_link['ArtifactID'])

        self.tag_published_outputs(mlmd, producer_id)
        tagged, _ = build_expected(self.source)
        tagged_links = {
            row['source']: row['fields'] for row in tagged['artifact_tasks']
        }
        self.assertEqual(
            source_link, tagged_links[f'mlmd.events[id={output["id"]}]']
        )
        self.assertEqual(
            input_link, tagged_links[f'mlmd.events[id={input_event["id"]}]']
        )

        binding = spec['root']['dag']['tasks']['consume']['inputs']['artifacts']
        input_path = next(
            row for row in paths if row['event_id'] == input_event['id']
        )
        for size in (191, 192):
            with self.subTest(input_key_characters=size):
                key = '界' * size
                input_path['step_key'] = key
                binding[key] = binding.pop('dataset')
                run['PipelineSpecManifest'] = yaml.safe_dump(spec)
                binding['dataset'] = binding.pop(key)
                expected, _ = build_expected(self.source)
                ref = f'mlmd.events[id={input_event["id"]}]'
                links = {
                    row['source']: row['fields']
                    for row in expected['artifact_tasks']
                }
                if size == 191:
                    self.assertEqual(key, links[ref]['ArtifactKey'])
                else:
                    self.assertNotIn(ref, links)
                    skips = {
                        row['source']: row['reason']
                        for row in expected['skips']
                    }
                    self.assertEqual(
                        'artifact key exceeds native width', skips[ref]
                    )
        input_path['step_key'] = 'dataset'

        output_path = next(
            row for row in paths if row['event_id'] == output['id']
        )
        output_path['step_key'] = '界' * 192
        upstream = binding['dataset']['taskOutputArtifact']
        upstream['outputArtifactKey'] = output_path['step_key']
        run['PipelineSpecManifest'] = yaml.safe_dump(spec)
        expected, _ = build_expected(self.source)
        skips = {row['source']: row['reason'] for row in expected['skips']}
        self.assertEqual(
            'artifact key exceeds native width',
            skips.get(f'mlmd.events[id={output["id"]}]'),
        )
        self.assertEqual(
            'artifact input has no verified upstream output',
            skips.get(f'mlmd.events[id={input_event["id"]}]'),
        )
        output_path['step_key'] = 'dataset'
        binding['dataset']['taskOutputArtifact']['outputArtifactKey'] = 'wrong'
        run['PipelineSpecManifest'] = yaml.safe_dump(spec)
        expected, _ = build_expected(self.source)
        ref = f'mlmd.events[id={input_event["id"]}]'
        self.assertNotIn(
            ref, {row['source'] for row in expected['artifact_tasks']}
        )
        skipped = {row['source']: row['reason'] for row in expected['skips']}
        self.assertEqual(
            'artifact input has no verified upstream output', skipped[ref]
        )

    def test_component_artifact_input_requires_exact_parent_evidence(
        self,
    ) -> None:
        for case in ('matching', 'wrong-key', 'wrong-artifact', 'cross-run'):
            with self.subTest(case=case):
                source = deepcopy(self.source)
                mlmd = source['mlmd']
                run = next(
                    row
                    for row in source['kfp']['run_details']
                    if row['DisplayName'] == 'success-first'
                )
                spec = yaml.safe_load(run['PipelineSpecManifest'])
                spec['root']['dag']['tasks']['consume']['inputs']['artifacts'][
                    'dataset'
                ] = {'componentInputArtifact': 'incoming-dataset'}
                run['PipelineSpecManifest'] = yaml.safe_dump(spec)
                child_event = next(
                    row
                    for row in mlmd['events']
                    if row['execution_id'] == 4 and row['type'] == 3
                )
                parent_event = dict(child_event, id=99000, execution_id=1)
                parent_key = 'incoming-dataset'
                if case == 'wrong-key':
                    parent_key = 'other-dataset'
                elif case == 'wrong-artifact':
                    parent_event['artifact_id'] = next(
                        row['id']
                        for row in mlmd['artifacts']
                        if row['id'] != child_event['artifact_id']
                    )
                elif case == 'cross-run':
                    parent_event['execution_id'] = 5
                    parent_prop = next(
                        row
                        for row in mlmd['execution_properties']
                        if row['execution_id'] == 4
                        and row['name'] == 'parent_dag_id'
                    )
                    parent_prop['int_value'] = 5
                mlmd['events'].append(parent_event)
                child_path = next(
                    row
                    for row in mlmd['event_paths']
                    if row['event_id'] == child_event['id']
                )
                mlmd['event_paths'].append(
                    dict(child_path, event_id=99000, step_key=parent_key)
                )

                expected, _ = build_expected(source)
                links = {
                    row['source']: row['fields']
                    for row in expected['artifact_tasks']
                }
                ref = f'mlmd.events[id={child_event["id"]}]'
                if case == 'matching':
                    self.assertEqual(
                        {
                            'UUID': edge_identity(
                                identity(
                                    'artifact', child_event['artifact_id']
                                ),
                                identity('execution', 4),
                                3,
                                -1,
                                'dataset',
                            ),
                            'TaskID': identity('execution', 4),
                            'ArtifactID': identity(
                                'artifact', child_event['artifact_id']
                            ),
                            'RunUUID': run['UUID'],
                            'Type': 3,
                            'ArtifactKey': 'dataset',
                        },
                        links[ref],
                    )
                else:
                    self.assertNotIn(ref, links)
                    skips = {
                        row['source']: row['reason']
                        for row in expected['skips']
                    }
                    self.assertEqual(
                        'artifact input has no verified parent component input',
                        skips[ref],
                    )

    def test_artifact_outputs_keep_the_producers_verified_iteration(
        self,
    ) -> None:
        props = self.source['mlmd']['execution_properties']
        for execution_id, index in ((self.first_producer, 0), (4, 1), (10, -1)):
            prop = dict.fromkeys(props[0])
            prop.update(
                execution_id=execution_id,
                name='iteration_index',
                int_value=index,
                is_custom_property=1,
            )
            props.append(prop)
        expected, _ = build_expected(self.source, verify_cache=True)
        for execution_id, name, index in (
            (self.first_producer, 'produce', 0),
            (4, 'consume', 1),
            (10, 'produce', None),
            (12, 'consume', None),
        ):
            with self.subTest(execution=execution_id):
                outputs = [
                    row['fields']
                    for row in expected['artifact_tasks']
                    if row['fields']['TaskID']
                    == identity('execution', execution_id)
                    and row['fields']['Type'] in (8, 9)
                ]
                self.assertTrue(outputs)
                for output in outputs:
                    if index is None:
                        self.assertEqual(9, output['Type'])
                        self.assertNotIn('Iteration', output)
                        self.assertNotIn('Producer', output)
                    else:
                        self.assertEqual(8, output['Type'])
                        self.assertEqual(index, output['Iteration'])
                        self.assertEqual(
                            {'taskName': name, 'iteration': str(index)},
                            output['Producer'],
                        )
        candidates = {row['source']: row for row in expected['cache_backfill']}
        for execution_id in (self.first_producer, 4):
            self.assertIn(
                'native_fingerprint',
                candidates[f'mlmd.executions[id={execution_id}]'],
            )

    def test_unsupported_event_type_and_invalid_paths_are_skipped(self) -> None:
        mlmd = self.source['mlmd']
        events, paths = mlmd['events'], mlmd['event_paths']
        unsupported, indexed, composite, empty, missing = events[:5]
        unsupported['type'] = 7
        index_step = {'is_index_step': 1, 'step_index': 0, 'step_key': ''}
        for event in (indexed, composite, empty):
            path = next(row for row in paths if row['event_id'] == event['id'])
            if event is composite:
                paths.append({**path, **index_step})
            elif event is indexed:
                path.update(index_step)
            else:
                path['step_key'] = ''
        paths[:] = [row for row in paths if row['event_id'] != missing['id']]

        expected, _ = build_expected(self.source)
        skipped = {row['source']: row['reason'] for row in expected['skips']}
        linked = {row['source'] for row in expected['artifact_tasks']}
        for event in (unsupported, indexed, composite, empty, missing):
            with self.subTest(event=event['id']):
                ref = f'mlmd.events[id={event["id"]}]'
                self.assertNotIn(ref, linked)
                self.assertEqual(
                    'unsupported artifact event type: 7'
                    if event is unsupported
                    else 'artifact event path must contain one nonempty named step',
                    skipped[ref],
                )
        fields = {
            row['source']: row for row in dispositions(self.source, expected)
        }
        self.assertEqual(
            'skip', fields[f'mlmd.events[{unsupported["id"]}].type']['status']
        )

    def test_retained_events_supply_artifact_ownership(self) -> None:
        mlmd = self.source['mlmd']
        artifact_id = identity('artifact', self.first_logs)
        baseline, _ = build_expected(self.source)
        mlmd['attributions'] = [
            row
            for row in mlmd['attributions']
            if row['artifact_id'] != self.first_logs
        ]
        expected, _ = build_expected(self.source)
        self.assertEqual(
            [''],
            [
                row['fields']['Namespace']
                for row in expected['artifacts']
                if row['target_uuid'] == artifact_id
            ],
        )
        baseline_links = [
            row
            for row in baseline['artifact_tasks']
            if row['fields']['ArtifactID'] == artifact_id
        ]
        self.assertEqual(2, len(baseline_links))
        self.assertEqual(
            baseline_links,
            [
                row
                for row in expected['artifact_tasks']
                if row['fields']['ArtifactID'] == artifact_id
            ],
        )

    def test_cross_namespace_events_skip_artifact_despite_attribution(
        self,
    ) -> None:
        mlmd = self.source['mlmd']
        cache_run = next(
            row
            for row in self.source['kfp']['run_details']
            if row['DisplayName'] == 'success-cache'
        )
        cache_run['Namespace'] = 'other-team'
        mlmd['attributions'] = [
            row
            for row in mlmd['attributions']
            if row['context_id'] != 3
            and (
                row['artifact_id'] != self.first_logs or row['context_id'] == 2
            )
        ]
        expected, _ = build_expected(self.source)
        artifact_id = identity('artifact', self.first_logs)
        self.assertNotIn(
            artifact_id, {row['target_uuid'] for row in expected['artifacts']}
        )
        self.assertNotIn(
            artifact_id,
            {row['fields']['ArtifactID'] for row in expected['artifact_tasks']},
        )
        skips = {row['source']: row['reason'] for row in expected['skips']}
        self.assertEqual(
            'source artifact spans KFP namespaces',
            skips[f'mlmd.artifacts[id={self.first_logs}]'],
        )
        for event in mlmd['events']:
            if event['artifact_id'] != self.first_logs:
                continue
            self.assertEqual(
                'dependent execution or artifact was skipped',
                skips[f'mlmd.events[id={event["id"]}]'],
            )

    def test_artifact_without_retained_events_requires_verified_attribution(
        self,
    ) -> None:
        mlmd = self.source['mlmd']
        mlmd['events'] = [
            row
            for row in mlmd['events']
            if (row['artifact_id'], row['execution_id'])
            != (self.first_logs, self.first_producer)
        ]
        execution = next(row for row in mlmd['executions'] if row['id'] == 6)
        execution['last_known_state'] = 0
        mlmd['attributions'] = [
            row
            for row in mlmd['attributions']
            if row['artifact_id'] != self.first_logs or row['context_id'] == 2
        ]
        artifact_id = identity('artifact', self.first_logs)
        expected, _ = build_expected(self.source)
        self.assertIn(
            artifact_id, {row['target_uuid'] for row in expected['artifacts']}
        )
        self.assertNotIn(
            artifact_id,
            {row['fields']['ArtifactID'] for row in expected['artifact_tasks']},
        )

        namespace = next(
            row
            for row in mlmd['context_properties']
            if row['context_id'] == 2 and row['name'] == 'namespace'
        )
        namespace['string_value'] = 'wrong-team'
        expected, _ = build_expected(self.source)
        self.assertNotIn(
            artifact_id, {row['target_uuid'] for row in expected['artifacts']}
        )
        self.assertIn(
            {
                'source': f'mlmd.artifacts[id={self.first_logs}]',
                'reason': 'MLMD artifact run context namespace differs from its KFP run',
                'severity': 'warning',
            },
            expected['skips'],
        )

    def test_builtin_artifact_types_preserve_identity_and_links(self) -> None:
        mlmd = self.source['mlmd']
        artifact = next(
            row
            for row in mlmd['artifacts']
            if row['uri'] == 's3://release-218-fixture/input'
        )
        artifact_id = identity('artifact', artifact['id'])
        baseline, _ = build_expected(self.source)
        links = [
            row
            for row in baseline['artifact_tasks']
            if row['fields']['ArtifactID'] == artifact_id
        ]
        self.assertTrue(links)
        metadata = next(
            row['fields']['Metadata']
            for row in baseline['artifacts']
            if row['target_uuid'] == artifact_id
        )
        mlmd['artifact_properties'].append(
            {
                'artifact_id': artifact['id'],
                'name': 'score',
                'is_custom_property': 1,
                'int_value': 4,
                'double_value': None,
                'string_value': None,
                'bool_value': None,
            }
        )
        types = {row['name']: row['id'] for row in mlmd['types']}
        next_type_id = max(types.values()) + 1
        for schema, value in (
            ('system.Artifact', 1),
            ('system.Model', 2),
            ('system.Dataset', 3),
            ('system.HTML', 4),
            ('system.Markdown', 5),
            ('system.Metrics', 6),
            ('system.ClassificationMetrics', 7),
            ('system.SlicedClassificationMetrics', 8),
        ):
            with self.subTest(schema=schema):
                if schema not in types:
                    types[schema] = next_type_id
                    mlmd['types'].append({'id': next_type_id, 'name': schema})
                    next_type_id += 1
                artifact['type_id'] = types[schema]
                projected, _ = build_expected(self.source)
                rows = [
                    row['fields']
                    for row in projected['artifacts']
                    if row['source'] == f'mlmd.artifacts[id={artifact["id"]}]'
                ]
                self.assertEqual(1, len(rows))
                self.assertEqual(artifact_id, rows[0]['UUID'])
                self.assertEqual(value, rows[0]['Type'])
                if schema == 'system.Metrics':
                    self.assertEqual(4, rows[0]['NumberValue'])
                    self.assertEqual(metadata, rows[0]['Metadata'])
                else:
                    self.assertIsNone(rows[0]['NumberValue'])
                    self.assertEqual(
                        {**metadata, 'score': 4}, rows[0]['Metadata']
                    )
                self.assertEqual(
                    links,
                    [
                        row
                        for row in projected['artifact_tasks']
                        if row['fields']['ArtifactID'] == artifact_id
                    ],
                )

    def test_unidentified_artifact_type_logs_and_skips(self) -> None:
        mlmd = self.source['mlmd']
        artifact = next(
            row
            for row in mlmd['artifacts']
            if row['uri'] == 's3://release-218-fixture/input'
        )
        source_ref = f'mlmd.artifacts[id={artifact["id"]}]'
        artifact_id = identity('artifact', artifact['id'])
        baseline, _ = build_expected(self.source)
        dependent_links = [
            row['source']
            for row in baseline['artifact_tasks']
            if row['fields']['ArtifactID'] == artifact_id
        ]
        self.assertTrue(dependent_links)
        unknown_id = max(row['id'] for row in mlmd['types']) + 1
        missing_id = unknown_id + 1
        mlmd['types'].append({'id': unknown_id, 'name': 'example.Custom'})

        for type_id, reason in (
            (unknown_id, 'unknown artifact type: example.Custom'),
            (
                missing_id,
                f'missing artifact type definition: type_id={missing_id}',
            ),
        ):
            with self.subTest(type_id=type_id):
                artifact['type_id'] = type_id
                with self.assertLogs(
                    'build_migration_fixture', level='WARNING'
                ) as logs:
                    expected, _ = build_expected(self.source)
                self.assertEqual(
                    [f'{source_ref}: {reason}'],
                    [record.getMessage() for record in logs.records],
                )
                self.assertIn(
                    {
                        'source': source_ref,
                        'reason': reason,
                        'severity': 'warning',
                    },
                    expected['skips'],
                )
                self.assertEqual(
                    [
                        row
                        for row in baseline['artifacts']
                        if row['source'] != source_ref
                    ],
                    expected['artifacts'],
                )
                self.assertEqual(
                    [
                        row
                        for row in baseline['artifact_tasks']
                        if row['source'] not in dependent_links
                    ],
                    expected['artifact_tasks'],
                )
                for link in dependent_links:
                    self.assertTrue(
                        any(
                            row['source'] == link
                            and row['reason']
                            == 'dependent execution or artifact was skipped'
                            for row in expected['skips']
                        )
                    )
                fields = dispositions(self.source, expected)
                self.assertTrue(
                    any(
                        row['source']
                        == f'mlmd.artifacts[{artifact["id"]}].type_id'
                        and row['status'] == 'skip'
                        and row['reason'] == reason
                        for row in fields
                    )
                )

    def test_integer_metric_and_metadata_scalar_are_preserved(self) -> None:
        types = {row['id']: row['name'] for row in self.source['mlmd']['types']}
        metric = next(
            row
            for row in self.source['mlmd']['artifacts']
            if types[row['type_id']] == 'system.Metrics'
        )
        accuracy = next(
            row
            for row in self.source['mlmd']['artifact_properties']
            if row['artifact_id'] == metric['id'] and row['name'] == 'accuracy'
        )
        accuracy['double_value'] = None
        accuracy['int_value'] = 1
        expected, _ = build_expected(self.source)
        targets = [
            row['fields']
            for row in expected['artifacts']
            if row['source'] == f'mlmd.artifacts[id={metric["id"]}]'
        ]
        self.assertEqual({'accuracy', 'loss'}, {row['Name'] for row in targets})
        self.assertEqual(
            1,
            next(
                row['NumberValue']
                for row in targets
                if row['Name'] == 'accuracy'
            ),
        )
        self.assertTrue(
            all(
                isinstance(row['Metadata']['store_session_info'], str)
                for row in targets
            )
        )
        self.assertTrue(
            any(
                row['source'].endswith('.int_value')
                and (
                    f'expected.artifacts[UUID={identity("artifact", metric["id"])}]'
                    '.fields.NumberValue'
                )
                in row['targets']
                and row['status'] == 'mapped'
                for row in dispositions(self.source, expected)
            )
        )

    def test_artifact_metadata_preserves_boolean_and_integer_types(
        self,
    ) -> None:
        properties = self.source['mlmd']['artifact_properties']
        for name, field, value in (
            ('enabled', 'bool_value', 1),
            ('reviewed', 'bool_value', 0),
            ('count', 'int_value', 1),
        ):
            row = dict.fromkeys(properties[0])
            row.update(artifact_id=1, name=name, is_custom_property=1)
            row[field] = value
            properties.append(row)

        expected, _ = build_expected(self.source)
        artifact = next(
            row['fields']
            for row in expected['artifacts']
            if row['source'] == 'mlmd.artifacts[id=1]'
        )
        metadata = json.loads(json.dumps(artifact['Metadata']))
        self.assertIs(metadata['enabled'], True)
        self.assertIs(metadata['reviewed'], False)
        self.assertIs(type(metadata['count']), int)
        self.assertEqual(1, metadata['count'])

    def test_unnamed_metric_keeps_named_metrics_and_links(self) -> None:
        mlmd = self.source['mlmd']
        property_rows = mlmd['artifact_properties']
        accuracy = next(
            row for row in property_rows if row['name'] == 'accuracy'
        )
        artifact_id = accuracy['artifact_id']
        property_index = len(property_rows)
        property_rows.append(dict(accuracy, name=''))

        expected, _ = build_expected(self.source)
        artifact_ref = f'mlmd.artifacts[id={artifact_id}]'
        rows = {
            row['metric_name']: row['fields']
            for row in expected['artifacts']
            if row['source'] == artifact_ref
        }
        self.assertEqual({'accuracy', 'loss'}, set(rows))
        primary = rows['accuracy']
        self.assertEqual(identity('artifact', artifact_id), primary['UUID'])
        self.assertEqual(0.875, primary['NumberValue'])
        self.assertEqual(0.125, primary['Metadata']['loss'])
        self.assertNotIn('', primary['Metadata'])
        self.assertNotIn('', rows['loss']['Metadata'])
        events = {
            f'mlmd.events[id={row["id"]}]'
            for row in mlmd['events']
            if row['artifact_id'] == artifact_id
        }
        links = {
            row['source']: row['fields']['ArtifactID']
            for row in expected['artifact_tasks']
            if row['source'] in events
        }
        self.assertTrue(events)
        self.assertEqual(dict.fromkeys(events, primary['UUID']), links)
        skipped = {row['source']: row for row in expected['skips']}
        metric_ref = (
            f'mlmd.artifact_properties[artifact_id={artifact_id},name=""]'
        )
        self.assertEqual(
            'scalar metric name is empty', skipped[metric_ref]['reason']
        )
        by_source = {
            row['source']: row for row in dispositions(self.source, expected)
        }
        value = by_source[
            f'mlmd.artifact_properties[{property_index}].double_value'
        ]
        self.assertEqual('skip', value['status'])
        self.assertEqual([], value['targets'])

    def test_empty_metric_artifact_and_its_links_have_skip_diagnostics(
        self,
    ) -> None:
        property_rows = self.source['mlmd']['artifact_properties']
        accuracy = next(
            row for row in property_rows if row['name'] == 'accuracy'
        )
        artifact_id = accuracy['artifact_id']
        property_rows[:] = [
            row
            for row in property_rows
            if row['artifact_id'] != artifact_id
            or row['name'] not in ('accuracy', 'loss')
        ]
        events = [
            row
            for row in self.source['mlmd']['events']
            if row['artifact_id'] == artifact_id
        ]
        self.assertTrue(events)
        for unnamed, reason in (
            (False, 'metrics artifact has no scalar numeric property'),
            (True, 'metrics artifact has no named scalar numeric property'),
        ):
            with self.subTest(unnamed=unnamed):
                if unnamed:
                    property_rows.append(dict(accuracy, name=''))
                expected, _ = build_expected(self.source)
                skipped = {row['source']: row for row in expected['skips']}
                artifact_ref = f'mlmd.artifacts[id={artifact_id}]'
                self.assertEqual(reason, skipped[artifact_ref]['reason'])
                self.assertNotIn(
                    artifact_ref,
                    {row['source'] for row in expected['artifacts']},
                )
                for event in events:
                    event_ref = f'mlmd.events[id={event["id"]}]'
                    self.assertEqual('warning', skipped[event_ref]['severity'])
                    self.assertNotIn(
                        event_ref,
                        {row['source'] for row in expected['artifact_tasks']},
                    )

    def test_unknown_execution_state_is_logged_and_skipped(self) -> None:
        execution_ref = 'mlmd.executions[id=4]'
        reason = 'MLMD execution state is UNKNOWN'
        for state in (0, None):
            with self.subTest(state=state):
                source = deepcopy(self.source)
                mlmd = source['mlmd']
                execution = next(
                    row for row in mlmd['executions'] if row['id'] == 4
                )
                execution['last_known_state'] = state
                with self.assertLogs(
                    'build_migration_fixture', level='WARNING'
                ) as logs:
                    expected, _ = build_expected(source)
                self.assertEqual(
                    [f'{execution_ref}: {reason}'],
                    [record.getMessage() for record in logs.records],
                )
                self.assertIn(
                    {
                        'source': execution_ref,
                        'target_uuid': identity('execution', 4),
                        'reason': reason,
                        'severity': 'warning',
                    },
                    expected['skips'],
                )
                tasks = {row['source'] for row in expected['tasks']}
                self.assertNotIn(execution_ref, tasks)
                self.assertIn(self.first_producer_ref, tasks)
                events = {
                    f'mlmd.events[id={event["id"]}]'
                    for event in mlmd['events']
                    if event['execution_id'] == 4
                }
                self.assertTrue(events)
                self.assertTrue(
                    events.isdisjoint(
                        row['source'] for row in expected['artifact_tasks']
                    )
                )
                self.assertTrue(
                    events <= {row['source'] for row in expected['skips']}
                )

    def test_unknown_execution_type_is_warning_skip(self) -> None:
        importer_type = next(
            row
            for row in self.source['mlmd']['types']
            if row['name'] == 'system.ImporterExecution'
        )
        importer_type['name'] = 'custom.UnknownExecution'
        expected, _ = build_expected(self.source)
        self.assertTrue(
            any(
                row['reason'] == 'unknown execution type'
                and row['severity'] == 'warning'
                for row in expected['skips']
            )
        )

    def test_missing_optional_property_gets_warning_and_default(self) -> None:
        properties = self.source['mlmd']['execution_properties']
        row = next(row for row in properties if row['name'] == 'display_name')
        properties.remove(row)
        expected, _ = build_expected(self.source)
        source_ref = f'mlmd.executions[id={row["execution_id"]}]'
        self.assertTrue(
            any(
                item['source'] == source_ref and item['severity'] == 'warning'
                for item in expected['diagnostics']
            )
        )
        task = next(
            item for item in expected['tasks'] if item['source'] == source_ref
        )
        self.assertEqual('', task['fields']['DisplayName'])


class CaptureRunsTest(unittest.TestCase):
    def test_api_capture_preserves_checkpoint_on_partial_write(self) -> None:
        script = Path(__file__).with_name('capture_api.py')
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory)
            checkpoint = output / 'runs.json'
            records = [
                {
                    'case': 'structure',
                    'run_id': 'existing-run',
                    'status': 'SUBMITTED',
                }
            ]
            checkpoint.write_text(json.dumps(records, indent=2) + '\n')
            before = checkpoint.read_bytes()
            write_text = Path.write_text

            def partial_write(path: Path, data: str, *args, **kwargs) -> int:
                write_text(path, data[:8], *args, **kwargs)
                raise OSError(errno.ENOSPC, 'simulated full disk')

            host = 'http://fixture.invalid'
            response = b'{"state": "SUCCEEDED"}'
            with (
                patch.dict(
                    os.environ, {'KFP218_OUTPUT': directory, 'KFP_HOST': host}
                ),
                patch(
                    'urllib.request.urlopen',
                    side_effect=[io.BytesIO(response), io.BytesIO(response)],
                ) as request,
            ):
                with patch.object(Path, 'write_text', partial_write):
                    with self.assertRaises(OSError) as failed:
                        runpy.run_path(str(script))
                self.assertEqual(errno.ENOSPC, failed.exception.errno)
                self.assertEqual(before, checkpoint.read_bytes())
                runpy.run_path(str(script))

            self.assertEqual(
                [call(f'{host}/apis/v2beta1/runs/existing-run', timeout=15)]
                * 2,
                request.call_args_list,
            )
            records[0]['status'] = 'SUCCEEDED'
            self.assertEqual(records, json.loads(checkpoint.read_text()))
            self.assertEqual(
                {'structure': {'state': 'SUCCEEDED'}},
                json.loads((output / 'api_runs.json').read_text()),
            )

    def test_wait_failure_records_the_run_and_resumes_before_submitting_cache(
        self,
    ) -> None:
        cases = {'success-first', 'success-cache'}
        for failure in (TimeoutError('wait expired'), KeyboardInterrupt()):
            with (
                self.subTest(failure=type(failure)),
                tempfile.TemporaryDirectory() as directory,
            ):
                output = Path(directory)
                run_record = output / 'runs.json'
                client = Mock()
                client.create_run_from_pipeline_package.side_effect = [
                    SimpleNamespace(run_id='producer-id'),
                    SimpleNamespace(run_id='cache-id'),
                ]

                def interrupted_wait(run_id: str, *, timeout: int) -> None:
                    self.assertEqual('producer-id', run_id)
                    self.assertEqual(900, timeout)
                    self.assertEqual(
                        [
                            {
                                'case': 'success-first',
                                'run_id': run_id,
                                'status': 'SUBMITTED',
                            }
                        ],
                        json.loads(run_record.read_text()),
                    )
                    raise failure

                client.wait_for_run_completion.side_effect = interrupted_wait
                with self.assertRaises(type(failure)):
                    capture_runs(client, output, cases)
                self.assertEqual(
                    1, client.create_run_from_pipeline_package.call_count
                )

                client.wait_for_run_completion.side_effect = None
                client.wait_for_run_completion.return_value = SimpleNamespace(
                    state='SUCCEEDED'
                )
                capture_runs(client, output, cases)
                self.assertEqual(
                    ['success-first', 'success-cache'],
                    [
                        c.kwargs['run_name']
                        for c in client.create_run_from_pipeline_package.call_args_list
                    ],
                )
                self.assertEqual(
                    [
                        call('producer-id', timeout=900),
                        call('producer-id', timeout=900),
                        call('cache-id', timeout=900),
                    ],
                    client.wait_for_run_completion.call_args_list,
                )
                self.assertEqual(
                    [
                        {
                            'case': 'success-first',
                            'run_id': 'producer-id',
                            'status': 'SUCCEEDED',
                        },
                        {
                            'case': 'success-cache',
                            'run_id': 'cache-id',
                            'status': 'SUCCEEDED',
                        },
                    ],
                    json.loads(run_record.read_text()),
                )

    def test_special_pipeline_cases_record_terminal_runs(self) -> None:
        cases = {
            'math': 'FAILED',
            'parameters': 'SUCCEEDED',
            'parameters-cached': 'SUCCEEDED',
            'metrics': 'SUCCEEDED',
        }
        client = Mock()
        client.create_run_from_pipeline_package.side_effect = (
            lambda *args, run_name, **kwargs: SimpleNamespace(run_id=run_name)
        )
        client.wait_for_run_completion.side_effect = lambda run_id, **kwargs: (
            SimpleNamespace(state=cases[run_id])
        )
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory)
            capture_runs(client, output, set(cases))
            self.assertEqual(
                [
                    {'case': case, 'run_id': case, 'status': state}
                    for case, state in cases.items()
                ],
                json.loads((output / 'runs.json').read_text()),
            )

    def test_cache_only_capture_requires_a_successful_producer(self) -> None:
        for producer, cached in (
            ('success-first', 'success-cache'),
            ('parameters', 'parameters-cached'),
        ):
            with (
                self.subTest(cached=cached),
                tempfile.TemporaryDirectory() as directory,
            ):
                output = Path(directory)
                (output / 'runs.json').write_text(
                    json.dumps(
                        [
                            {
                                'case': producer,
                                'run_id': 'producer-id',
                                'status': 'FAILED',
                            },
                        ]
                    )
                )
                client = Mock()
                with self.assertRaisesRegex(
                    RuntimeError, f'{producer} must succeed'
                ):
                    capture_runs(client, output, {cached})
                client.create_run_from_pipeline_package.assert_not_called()


if __name__ == '__main__':
    unittest.main()
