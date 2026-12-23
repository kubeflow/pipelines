"""Build the PR 1 source contract from the released MySQL snapshot.

Expected fields are deliberately limited to mappings settled by the migration
design. Unsettled fields remain visible in ``unresolved``; this script must not
silently invent a target representation for them.
"""

import base64
import hashlib
import json
import logging
import re
import subprocess
import sys
import uuid
from collections import defaultdict
from collections.abc import Callable
from dataclasses import dataclass
from functools import cache
from pathlib import Path

import yaml
from google.protobuf.json_format import MessageToDict, ParseDict
from google.protobuf.message import DecodeError
from google.protobuf.struct_pb2 import Struct, Value

LOGGER = logging.getLogger(__name__)
LEGACY_FINGERPRINT_FIELD = (
    'StatusMetadata.customProperties.legacy_cache_fingerprint'
)
FIXTURE_DIR = Path(__file__).resolve().parents[1] / 'testdata' / 'release_218'
# Keep these values aligned with the v2 ArtifactType enum and runtime mapping.
ARTIFACT_TYPES = {
    'system.Artifact': 1,
    'system.Model': 2,
    'system.Dataset': 3,
    'system.HTML': 4,
    'system.Markdown': 5,
    'system.Metrics': 6,
    'system.ClassificationMetrics': 7,
    'system.SlicedClassificationMetrics': 8,
}
TABLES = {
    'run_details': ('kfp', 'run_details'),
    'tasks': ('kfp', 'tasks'),
    'Type': ('mlmd', 'types'),
    'Context': ('mlmd', 'contexts'),
    'ContextProperty': ('mlmd', 'context_properties'),
    'Execution': ('mlmd', 'executions'),
    'ExecutionProperty': ('mlmd', 'execution_properties'),
    'Association': ('mlmd', 'associations'),
    'Artifact': ('mlmd', 'artifacts'),
    'ArtifactProperty': ('mlmd', 'artifact_properties'),
    'Attribution': ('mlmd', 'attributions'),
    'Event': ('mlmd', 'events'),
    'EventPath': ('mlmd', 'event_paths'),
    'ParentContext': ('mlmd', 'parent_contexts'),
}
SCHEMAS = re.compile(
    r'^CREATE TABLE `([^`]+)` \(\n(.*?)^\) ENGINE=', re.M | re.S
)
INSERTS = re.compile(r'^INSERT INTO `([^`]+)` VALUES (.*);$', re.M)
COLUMN = re.compile(r'^  `([^`]+)` ', re.M)
ESCAPES = {'0': '\0', 'b': '\b', 'n': '\n', 'r': '\r', 't': '\t', 'Z': '\x1a'}


def sql_values(values: str) -> list[list[object]]:
    """Read mysqldump VALUES tuples without executing source SQL."""
    rows = []
    index = 0
    while index < len(values):
        assert values[index] == '(', values[index : index + 30]
        index += 1
        row = []
        while True:
            if values[index] == "'":
                index += 1
                chars = []
                while True:
                    char = values[index]
                    index += 1
                    if char == "'":
                        break
                    if char == '\\':
                        char = values[index]
                        index += 1
                        char = ESCAPES.get(char, char)
                    chars.append(char)
                value = ''.join(chars)
            else:
                end = index
                while end < len(values) and values[end] not in ',)':
                    end += 1
                token = values[index:end]
                if token == 'NULL':
                    value = None
                elif re.fullmatch(r'-?\d+', token):
                    value = int(token)
                else:
                    value = float(token)
                index = end
            row.append(value)
            delimiter = values[index]
            index += 1
            if delimiter == ')':
                break
            assert delimiter == ',', delimiter
        rows.append(row)
        if index < len(values):
            assert values[index] == ',', values[index]
            index += 1
    return rows


def source_from_sql() -> dict:
    sql = (FIXTURE_DIR / 'source.sql').read_text()
    columns = {
        name: COLUMN.findall(body)
        for name, body in SCHEMAS.findall(sql)
        if name in TABLES
    }
    assert set(columns) == set(TABLES), set(TABLES) - set(columns)
    source = {'kfp': {}, 'mlmd': {}}
    for section, key in TABLES.values():
        source[section][key] = []
    for name, values in INSERTS.findall(sql):
        if name not in TABLES:
            continue
        section, key = TABLES[name]
        for fields in sql_values(values):
            assert len(fields) == len(columns[name]), name
            source[section][key].append(dict(zip(columns[name], fields)))
    for section in source.values():
        for table, rows in section.items():
            if table == 'event_paths':
                # The dump records steps in path order without a position column.
                rows.sort(key=lambda row: str(row['event_id']))
                continue
            rows.sort(
                key=lambda row: (
                    str(row.get('id', row.get('UUID', ''))),
                    json.dumps(row, sort_keys=True),
                )
            )
    return source


def identity(kind: str, source_id: int | str) -> str:
    return str(uuid.uuid5(uuid.NAMESPACE_DNS, f'{kind}:{source_id}'))


def artifact_source(artifact_id: int) -> str:
    return f'mlmd.artifacts[id={artifact_id}]'


def edge_identity(
    artifact: str, task: str, io_type: int, iteration: int, key: str
) -> str:
    # Match encoding/json before hashing the native link tuple.
    payload = json.dumps(
        ['artifact-task', artifact, task, io_type, iteration, key],
        ensure_ascii=False,
        separators=(',', ':'),
    )
    for character in '<>&\u2028\u2029':
        payload = payload.replace(character, f'\\u{ord(character):04x}')
    return str(uuid.uuid5(uuid.NAMESPACE_DNS, payload))


def unnamed_metric_ref(artifact_id: int) -> str:
    return f'mlmd.artifact_properties[artifact_id={artifact_id},name=""]'


def typed_property(row: dict) -> dict:
    for field, kind in (
        ('int_value', 'int'),
        ('double_value', 'double'),
        ('string_value', 'string'),
        ('bool_value', 'bool'),
    ):
        if row[field] is not None:
            return {
                'kind': kind,
                'value': bool(row[field]) if kind == 'bool' else row[field],
            }
    return {'kind': 'unset', 'value': None}


@dataclass
class PropertyIndex:
    standard: dict[int, dict]
    custom: dict[int, dict]


def property_index(rows: list[dict], owner: str) -> PropertyIndex:
    result = PropertyIndex(standard=defaultdict(dict), custom=defaultdict(dict))
    for row in rows:
        properties = (
            result.custom if row['is_custom_property'] else result.standard
        )
        owner_properties = properties[row[owner]]
        assert row['name'] not in owner_properties, (owner, row)
        owner_properties[row['name']] = typed_property(row)
    return result


ScalarPropertyValue = str | int | float | bool | None


def property_value(
    props: dict, name: str, default: ScalarPropertyValue = None
) -> ScalarPropertyValue:
    return props[name]['value'] if name in props else default


def is_imported_canceled_root(props: dict, run: dict) -> bool:
    source = run.get('ImportedFrom')
    if (
        run['State'] != 'CANCELED'
        or not source
        or property_value(props, 'kfp_transfer_source') != source
    ):
        return False
    original = property_value(props, 'kfp_transfer_original')
    if not isinstance(original, str):
        return False
    try:
        node = json.loads(original)
    except json.JSONDecodeError:
        return False
    return (
        isinstance(node, dict)
        and node.get('name') == f'run/{run["UUID"]}'
        and node.get('last_known_state') == 'CANCELED'
    )


PARAMETER_COLUMNS = {'inputs': 'InputParameters', 'outputs': 'OutputParameters'}
MLMD_INPUT, MLMD_OUTPUT = 3, 4
TASK_OUTPUT_INPUT, COMPONENT_INPUT, ITERATOR_OUTPUT, OUTPUT = 2, 3, 8, 9
ARTIFACT_KEY_MAX_CHARS = 191


def pipeline_task_spec(
    specs: dict,
    tasks: list,
    scope_parents: dict[str, str | None],
    verified_roots: set[str],
) -> Callable[[str], tuple[dict, dict]]:
    """Resolve a projected task against its saved component DAG."""
    tasks_by_uuid = {task['UUID']: task for task in tasks}

    @cache
    def task_spec(task_id: str) -> tuple[dict, dict]:
        task = tasks_by_uuid[task_id]
        spec = specs[task['RunUUID']]
        parent = tasks_by_uuid.get(scope_parents[task_id])
        if parent is None:
            component = (
                spec.get('root', {}) if task_id in verified_roots else {}
            )
            return {}, component
        if parent['RunUUID'] != task['RunUUID']:
            return {}, {}
        parent_spec, component = task_spec(parent['UUID'])
        if (
            task['Name'] == parent['Name']
            and 'iterationIndex' in task['TypeAttrs']
            and 'iterationCount' in parent['TypeAttrs']
            and 'parameterIterator' in parent_spec
        ):
            return parent_spec, component
        spec_task = (
            component.get('dag', {}).get('tasks', {}).get(task['Name'], {})
        )
        component_name = spec_task.get('componentRef', {}).get('name')
        return spec_task, spec.get('components', {}).get(component_name, {})

    return task_spec


def detached_task_scopes(
    specs: dict, tasks: list, detached_tasks: set[str], verified_roots: set[str]
) -> dict[str, str]:
    """Recover only unambiguous top-level DAG scope for lineage."""
    tasks_by_run = defaultdict(list)
    for task in tasks:
        tasks_by_run[task['RunUUID']].append(task)
    scopes = {}
    for task in tasks:
        if (
            task['UUID'] not in detached_tasks
            or 'iterationIndex' in task['TypeAttrs']
        ):
            continue
        name = task['Name']
        run_tasks = tasks_by_run[task['RunUUID']]
        spec = specs[task['RunUUID']]
        root = spec.get('root', {})
        if name not in root.get('dag', {}).get('tasks', {}):
            continue
        if (
            any(
                name in component.get('dag', {}).get('tasks', {})
                for component in spec.get('components', {}).values()
            )
            or sum(peer['Name'] == name for peer in run_tasks) != 1
        ):
            continue
        roots = [peer for peer in run_tasks if peer['UUID'] in verified_roots]
        if len(roots) == 1:
            scopes[task['UUID']] = roots[0]['UUID']
    return scopes


def decode_execution_parameters(encoded: str) -> Struct:
    prefix, marker, payload = encoded.partition('::')
    if prefix != 'mlmd-struct' or not marker:
        raise ValueError('Unexpected MLMD execution parameter encoding')
    return Struct.FromString(base64.b64decode(payload, validate=True))


def project_parameters(
    runs: dict,
    tasks: list,
    exec_props: dict,
    scope_parents: dict[str, str | None],
    task_spec: Callable[[str], tuple[dict, dict]],
) -> None:
    """Add captured values and prove parameter origins within each saved
    DAG."""
    tasks_by_uuid = {task['UUID']: task for task in tasks}
    siblings = defaultdict(list)
    for task in tasks:
        siblings[
            task['RunUUID'], scope_parents[task['UUID']], task['Name']
        ].append(task)

    @cache
    def parameters(task_id: str, direction: str) -> dict[str, Value] | None:
        encoded = property_value(exec_props[task_id], direction)
        if encoded is None:
            return None
        return decode_execution_parameters(encoded).fields

    @cache
    def parameter_output(task_id: str, key: str) -> tuple[Value, str] | None:
        task = tasks_by_uuid[task_id]
        attrs = task['TypeAttrs']
        if not key or 'iterationIndex' in attrs or 'iterationCount' in attrs:
            return None
        if task['Type'] == 2:
            value = (parameters(task_id, 'outputs') or {}).get(key)
            return (value, task['Name']) if value is not None else None

        _, component = task_spec(task_id)
        output = (
            component.get('dag', {})
            .get('outputs', {})
            .get('parameters', {})
            .get(key, {})
        )
        selector = output.get('valueFromParameter')
        if not selector:
            return None
        captured = property_value(
            exec_props[task_id], 'parameter_producer_task'
        )
        if not isinstance(captured, str):
            return None
        try:
            recorded = decode_execution_parameters(captured).fields.get(key)
            if recorded is None or json.loads(recorded.string_value) != output:
                return None
        except (ValueError, DecodeError):
            return None
        child_name = selector.get('producerSubtask')
        child_key = selector.get('outputParameterKey')
        if not child_name or not child_key:
            return None
        children = siblings[task['RunUUID'], task_id, child_name]
        if len(children) != 1 or children[0]['ParentTaskUUID'] != task_id:
            return None
        evidence = parameter_output(children[0]['UUID'], child_key)
        if evidence is None:
            return None
        value, _ = evidence
        # The native DAG output names the child that forwarded the value.
        return value, child_name

    def iterator_origin(task: dict, iterator: dict, value: Value) -> dict:
        index_property = exec_props[task['UUID']].get('iteration_index', {})
        if index_property.get('kind') != 'int':
            return {}
        index = index_property['value']
        parent_id = scope_parents[task['UUID']]
        parent = tasks_by_uuid.get(parent_id)
        if (
            parent is None
            or parent['RunUUID'] != task['RunUUID']
            or parent['Name'] != task['Name']
            or 'iterationCount' not in parent['TypeAttrs']
        ):
            return {}
        items = iterator.get('items', {})
        if items.get('inputParameter'):
            values = (parameters(parent_id, 'inputs') or {}).get(
                items['inputParameter']
            )
        elif isinstance(items.get('raw'), str):
            values = Value(string_value=items['raw'])
        else:
            return {}
        if values is None:
            return {}
        if values.WhichOneof('kind') == 'string_value':
            try:
                decoded = json.loads(values.string_value)
            except json.JSONDecodeError:
                return {}
            if not isinstance(decoded, list):
                return {}
            values = ParseDict(decoded, Value())
        if values.WhichOneof('kind') != 'list_value':
            return {}
        entries = values.list_value.values
        if not 0 <= index < len(entries) or entries[index] != value:
            return {}
        return {
            'type': 'ITERATOR_INPUT',
            'producer': {'taskName': task['Name'], 'iteration': str(index)},
        }

    def input_origin(task: dict, key: str, value: Value) -> dict:
        spec_task, component = task_spec(task['UUID'])
        if task['Type'] == 1:
            runtime = json.loads(
                runs[task['RunUUID']]['RuntimeParameters'] or '{}'
            )
            if key in runtime and ParseDict(runtime[key], Value()) == value:
                return {'type': 'RUNTIME_VALUE_INPUT'}
            return {}

        bindings = spec_task.get('inputs', {}).get('parameters', {})
        binding = bindings.get(key, {})
        iterator = spec_task.get('parameterIterator', {})
        if (
            key == iterator.get('itemInput')
            and 'iterationIndex' in task['TypeAttrs']
        ):
            return iterator_origin(task, iterator, value)
        constant = binding.get('runtimeValue', {})
        if (
            'constant' in constant
            and ParseDict(constant['constant'], Value()) == value
        ):
            return {'type': 'RUNTIME_VALUE_INPUT'}
        parent_id = scope_parents[task['UUID']]
        parent_key = binding.get('componentInputParameter')
        if (
            parent_key
            and (parameters(parent_id, 'inputs') or {}).get(parent_key) == value
        ):
            return {'type': 'COMPONENT_INPUT'}
        output = binding.get('taskOutputParameter')
        if output:
            producer_name = output.get('producerTask')
            output_key = output.get('outputParameterKey')
            if not producer_name or not output_key:
                return {}
            producers = siblings[task['RunUUID'], parent_id, producer_name]
            if len(producers) == 1 and producers[0]['UUID'] != task['UUID']:
                evidence = parameter_output(producers[0]['UUID'], output_key)
                if evidence is not None and evidence[0] == value:
                    return {
                        'type': 'TASK_OUTPUT_INPUT',
                        'producer': {'taskName': evidence[1]},
                    }

        if key == iterator.get('itemInput'):
            return {}

        definitions = component.get('inputDefinitions', {}).get(
            'parameters', {}
        )
        default = definitions.get(key, {})
        if (
            key not in bindings
            and 'defaultValue' in default
            and ParseDict(default['defaultValue'], Value()) == value
        ):
            return {'type': 'COMPONENT_DEFAULT_INPUT'}
        return {}

    for task in tasks:
        for direction, column in PARAMETER_COLUMNS.items():
            values = parameters(task['UUID'], direction)
            if values is None:
                continue
            entries = []
            for key, value in sorted(values.items()):
                entry = {'parameterKey': key, 'value': MessageToDict(value)}
                if direction == 'inputs':
                    entry.update(input_origin(task, key, value))
                elif task['Type'] == 2 and task['Name']:
                    producer = {'taskName': task['Name']}
                    index = task['TypeAttrs'].get('iterationIndex')
                    entry.update(type='OUTPUT', producer=producer)
                    if index is not None:
                        entry['type'] = 'ITERATOR_OUTPUT'
                        producer['iteration'] = index
                entries.append(entry)
            task[column] = entries


def verify_legacy_payload(rows: list[dict]) -> None:
    fields = {
        'UUID': 'UUID',
        'Namespace': 'Namespace',
        'PipelineName': 'PipelineName',
        'RunID': 'RunUUID',
        'PodName': 'PodName',
        'MLMDExecutionID': 'MLMDExecutionID',
        'CreatedTimestamp': 'CreatedTimestamp',
        'StartedTimestamp': 'StartedTimestamp',
        'FinishedTimestamp': 'FinishedTimestamp',
        'Fingerprint': 'Fingerprint',
        'Name': 'Name',
        'ParentTaskId': 'ParentTaskUUID',
        'State': 'State',
        'MLMDInputs': 'MLMDInputs',
        'MLMDOutputs': 'MLMDOutputs',
    }
    for row in rows:
        payload = json.loads(row['Payload'])
        for payload_field, row_field in fields.items():
            assert payload[payload_field] == row[row_field], (
                row['UUID'],
                payload_field,
            )
        for field in ('StateHistory', 'ChildrenPods'):
            saved = json.loads(row[field]) if row[field] else None
            assert payload[field] == saved, (row['UUID'], field)


def unique_cache_rows(tasks: list[dict]) -> dict[tuple[int, str], dict]:
    cache_rows = defaultdict(list)
    for task in tasks:
        if task['MLMDExecutionID']:
            cache_rows[int(task['MLMDExecutionID']), task['RunUUID']].append(
                task
            )
    return {key: rows[0] for key, rows in cache_rows.items() if len(rows) == 1}


@dataclass
class TaskProjection:
    """Task evidence needed to project artifact lineage and verify cache
    keys."""

    tasks_by_uuid: dict[str, dict]
    scope_parents: dict[str, str | None]
    task_spec: Callable[[str], tuple[dict, dict]]
    skip_severities: dict[int, str]
    cache_rows: dict[tuple[int, str], dict]


def build_expected(
    source: dict, *, verify_cache: bool = False
) -> tuple[dict, list[dict]]:
    kfp, mlmd = source['kfp'], source['mlmd']
    verify_legacy_payload(kfp['tasks'])
    types = {row['id']: row['name'] for row in mlmd['types']}
    contexts = {row['id']: row for row in mlmd['contexts']}
    runs = {row['UUID']: row for row in kfp['run_details']}
    specs = {
        run_id: yaml.safe_load(run['PipelineSpecManifest']) or {}
        for run_id, run in runs.items()
    }
    exec_props = property_index(
        mlmd['execution_properties'], 'execution_id'
    ).custom
    artifact_props = property_index(
        mlmd['artifact_properties'], 'artifact_id'
    ).custom

    expected = {
        'run_details': [
            {'source': f'kfp.run_details[UUID={row["UUID"]}]', 'fields': row}
            for row in kfp['run_details']
        ],
        'tasks': [],
        'artifacts': [],
        'artifact_tasks': [],
        'api': [],
        'old_task_aliases': [],
        'skips': [],
        'diagnostics': [],
    }
    for context in mlmd['contexts']:
        if (
            types[context['type_id']] == 'system.PipelineRun'
            and context['name'] not in runs
        ):
            expected['skips'].append(
                {
                    'source': f'mlmd.contexts[id={context["id"]}]',
                    'reason': 'run context has no matching run_details row',
                    'severity': 'warning',
                }
            )
    unresolved = []
    tasks = project_tasks(
        kfp['tasks'],
        mlmd,
        types,
        contexts,
        runs,
        specs,
        exec_props,
        expected,
        unresolved,
    )
    project_artifacts(
        mlmd,
        types,
        contexts,
        runs,
        artifact_props,
        tasks.tasks_by_uuid,
        expected,
        unresolved,
    )
    unverified_outputs = project_artifact_links(
        mlmd, exec_props, tasks, expected, unresolved
    )

    for run_id in sorted(runs):
        rows = [
            row
            for row in expected['tasks']
            if row['fields'] and row['fields']['RunUUID'] == run_id
        ]
        expected['api'].append(
            {
                'run_id': run_id,
                'task_ids': sorted(row['target_uuid'] for row in rows),
                'source_api_file': 'api_runs.json',
                'status': 'pending_field_mapping',
            }
        )
    for name in ('tasks', 'artifacts', 'artifact_tasks'):
        expected[name].sort(key=lambda row: (row['target_uuid'], row['source']))
    if verify_cache:
        expected['cache_backfill'] = cache_backfill_expectations(
            expected,
            runs,
            specs,
            tasks.task_spec,
            exec_props,
            mlmd,
            tasks.cache_rows,
            unverified_outputs,
        )
    return expected, unresolved


def project_tasks(
    legacy_tasks: list[dict],
    mlmd: dict,
    types: dict[int, str],
    contexts: dict[int, dict],
    runs: dict[str, dict],
    specs: dict[str, dict],
    exec_props: dict[int, dict],
    expected: dict,
    unresolved: list[dict],
) -> TaskProjection:
    """Project executions and legacy aliases, including their lineage scope."""
    namespace_conflicts = {}
    for row in legacy_tasks:
        run = runs.get(row['RunUUID'])
        if not row['MLMDExecutionID'] or run is None:
            continue
        # This capture is single-user. Legacy rows may omit the namespace.
        if row['Namespace'] not in ('', '-', run['Namespace']):
            namespace_conflicts[row['UUID']] = (
                f'legacy cache row namespace {row["Namespace"]!r} '
                f'differs from owning run namespace {run["Namespace"]!r}'
            )
    cache_rows = unique_cache_rows(
        [row for row in legacy_tasks if row['UUID'] not in namespace_conflicts]
    )
    exec_runs = defaultdict(set)
    for association in mlmd['associations']:
        context = contexts[association['context_id']]
        if types[context['type_id']] == 'system.PipelineRun':
            exec_runs[association['execution_id']].add(context['name'])

    execution_rows = {row['id']: row for row in mlmd['executions']}
    execution_skips = {}
    cross_run_children = set()
    verified_roots = set()
    skip_severities = {}

    def execution_skip(
        execution_id: int, visiting: set[int] | None = None
    ) -> tuple[str, str] | None:
        if execution_id in execution_skips:
            return execution_skips[execution_id]
        if visiting is None:
            visiting = set()
        if execution_id in visiting:
            return 'execution parent cycle', 'error'
        row = execution_rows[execution_id]
        owned_runs = exec_runs[execution_id]
        if row['last_known_state'] in (0, None):
            reason = 'MLMD execution state is UNKNOWN'
            LOGGER.warning('mlmd.executions[id=%s]: %s', execution_id, reason)
            result = (reason, 'warning')
        elif len(owned_runs) != 1 or not owned_runs <= runs.keys():
            result = ('run context has no matching run_details row', 'warning')
        elif types[row['type_id']] not in (
            'system.DAGExecution',
            'system.ContainerExecution',
            'system.ImporterExecution',
        ):
            result = ('unknown execution type', 'warning')
        else:
            parent = property_value(exec_props[execution_id], 'parent_dag_id')
            parent_runs = exec_runs.get(parent, set())
            if parent and parent not in execution_rows:
                result = (f'missing parent execution:{parent}', 'error')
            elif (
                parent
                and len(parent_runs) == 1
                and parent_runs <= runs.keys()
                and parent_runs != owned_runs
            ):
                cross_run_children.add(execution_id)
                result = None
            elif (
                parent
                and parent_runs == owned_runs
                and types.get(execution_rows[parent]['type_id'])
                != 'system.DAGExecution'
            ):
                result = (
                    f'parent execution:{parent} must be a DAG execution',
                    'error',
                )
            elif parent:
                parent_result = execution_skip(
                    parent, visiting | {execution_id}
                )
                if parent_result:
                    result = (f'parent execution:{parent} was skipped', 'error')
                else:
                    result = None
            else:
                result = None
        execution_skips[execution_id] = result
        return result

    @cache
    def execution_task_type(execution_id: int) -> int:
        row = execution_rows[execution_id]
        kind = types[row['type_id']]
        if kind == 'system.ContainerExecution':
            return 2
        if kind == 'system.ImporterExecution':
            return 7
        props = exec_props[execution_id]
        parent = property_value(props, 'parent_dag_id')
        if not parent:
            return 1
        name = property_value(props, 'task_name', '')
        exit_marker = (
            props.get('is_exit_handler', props.get('exit_handler')) or {}
        )
        is_exit_handler = (
            exit_marker.get('kind') == 'bool' and exit_marker['value'] is True
        ) or (
            exit_marker.get('kind') == 'string'
            and exit_marker['value'] == 'true'
        )
        if is_exit_handler or name.startswith(
            ('exit-handler-', 'on-exit-', 'onexit-')
        ):
            return 6
        if name.startswith('condition-branches-'):
            return 3
        if (
            name.startswith('condition-')
            and exec_runs[parent] == exec_runs[execution_id]
        ):
            parent_type = execution_task_type(parent)
            (run_id,) = exec_runs[execution_id]
            if parent_type == 3 or (
                parent_type == 1
                and execution_rows[parent]['name'] == f'run/{run_id}'
                and re.fullmatch(r'condition-[0-9]+', name)
            ):
                return 4
        return 5 if 'iteration_count' in props else 8

    def resolve_cached_producer(
        execution: dict, run_id: str, cached_id: ScalarPropertyValue
    ) -> tuple[str | None, str | None]:
        if not isinstance(cached_id, str) or not re.fullmatch(
            r'[1-9][0-9]{0,18}', cached_id
        ):
            return None, 'invalid cached execution ID'
        if execution['last_known_state'] != 5:
            return (
                None,
                'cached execution ID records a lookup without confirmed reuse',
            )
        producer_id = int(cached_id)
        if producer_id == execution['id']:
            return None, 'cached execution ID references itself'
        producer = execution_rows.get(producer_id)
        if (
            producer is None
            or producer['last_known_state'] != 3
            or types.get(producer['type_id']) != 'system.ContainerExecution'
            or execution_skip(producer_id)
        ):
            return (
                None,
                f'cached execution ID {cached_id} has no retained COMPLETE producer',
            )
        (producer_run_id,) = exec_runs[producer_id]
        if runs[producer_run_id]['Namespace'] != runs[run_id]['Namespace']:
            return (
                None,
                f'cached execution ID {cached_id} belongs to a different namespace',
            )
        for execution_id, owner_run in (
            (execution['id'], run_id),
            (producer_id, producer_run_id),
        ):
            namespace = property_value(exec_props[execution_id], 'namespace')
            if namespace not in (None, '', '-', runs[owner_run]['Namespace']):
                return (
                    None,
                    f'cached execution ID {cached_id}: execution {execution_id} namespace differs from its KFP run',
                )
        pipeline_name = specs[run_id].get('pipelineInfo', {}).get('name')
        producer_pipeline = (
            specs[producer_run_id].get('pipelineInfo', {}).get('name')
        )
        if not pipeline_name or pipeline_name != producer_pipeline:
            return (
                None,
                f'cached execution ID {cached_id} has no verified matching pipeline',
            )
        return identity('execution', producer_id), None

    for row in mlmd['executions']:
        source_ref = f'mlmd.executions[id={row["id"]}]'
        skip = execution_skip(row['id'])
        if skip:
            reason, severity = skip
            skip_severities[row['id']] = severity
            expected['skips'].append(
                {
                    'source': source_ref,
                    'target_uuid': identity('execution', row['id']),
                    'reason': reason,
                    'severity': severity,
                }
            )
            continue
        props = exec_props[row['id']]
        owned_runs = exec_runs[row['id']]
        (run_id,) = owned_runs
        if 'display_name' not in props:
            expected['diagnostics'].append(
                {
                    'source': source_ref,
                    'reason': 'missing optional display_name; default to empty',
                    'severity': 'warning',
                }
            )
        parent = property_value(props, 'parent_dag_id')
        if row['id'] in cross_run_children:
            reason = f'ignored cross-run parent execution:{parent}'
            LOGGER.warning('%s: %s', source_ref, reason)
            expected['diagnostics'].append(
                {'source': source_ref, 'reason': reason, 'severity': 'warning'}
            )
        name = property_value(props, 'task_name', '')
        task_type = execution_task_type(row['id'])
        target_id = identity('execution', row['id'])
        is_verified_root = task_type == 1 and row['name'] == f'run/{run_id}'
        if is_verified_root:
            verified_roots.add(target_id)
        cache_row = cache_rows.get((row['id'], run_id), {})
        run = runs[run_id]
        state = {1: 0, 2: 1, 3: 2, 4: 4, 5: 5, 6: 3}[row['last_known_state']]
        finished = cache_row.get('FinishedTimestamp') or 0
        terminal_run_state = {'SUCCEEDED': 2, 'FAILED': 4}.get(run['State'])
        if is_verified_root and state == 1 and terminal_run_state is not None:
            state = terminal_run_state
            finished = finished or run['FinishedAtInSec'] or 0
        elif (
            task_type == 1
            and row['last_known_state'] == 6
            and is_imported_canceled_root(props, run)
        ):
            state = 4
        mlmd_pod_name = property_value(props, 'pod_name')
        pod_name = cache_row.get('PodName') or mlmd_pod_name
        pod = {'name': pod_name} if pod_name else None
        if (
            pod
            and pod_name == mlmd_pod_name
            and property_value(props, 'pod_uid')
        ):
            pod['uid'] = property_value(props, 'pod_uid')
        type_attrs = {
            target: str(property_value(props, source))
            for source, target in (
                ('iteration_index', 'iterationIndex'),
                ('iteration_count', 'iterationCount'),
            )
            if property_value(props, source) is not None
        }
        cached_id = property_value(props, 'cached_execution_id')
        cached_task_id = None
        has_cached_reference = cached_id is not None and cached_id != ''
        if has_cached_reference:
            cached_task_id, reason = resolve_cached_producer(
                row, run_id, cached_id
            )
            if reason:
                expected['diagnostics'].append(
                    {
                        'source': source_ref,
                        'reason': reason,
                        'severity': 'warning',
                    }
                )
        custom_properties = {}
        legacy_fingerprint = property_value(props, 'cache_fingerprint', '')
        if legacy_fingerprint and row['last_known_state'] in (3, 5):
            custom_properties['legacy_cache_fingerprint'] = legacy_fingerprint
        if cached_task_id:
            custom_properties['cached_task_id'] = cached_task_id
        expected['tasks'].append(
            {
                'source': source_ref,
                'target_uuid': target_id,
                'disposition': 'mlmd_execution',
                'fields': {
                    'UUID': target_id,
                    'RunUUID': run_id,
                    'Namespace': property_value(
                        props, 'namespace', run['Namespace']
                    ),
                    'Name': name,
                    'DisplayName': property_value(props, 'display_name', ''),
                    'CreatedAtInSec': cache_row.get('CreatedTimestamp')
                    or row['create_time_since_epoch'] // 1000,
                    'StartedInSec': cache_row.get('StartedTimestamp') or 0,
                    'FinishedInSec': finished,
                    'Pods': [pod] if pod else [],
                    'TypeAttrs': type_attrs,
                    **(
                        {
                            'StatusMetadata': {
                                'customProperties': custom_properties
                            }
                        }
                        if custom_properties
                        else {}
                    ),
                    'Type': task_type,
                    'State': state,
                    'ParentTaskUUID': identity('execution', parent)
                    if parent and row['id'] not in cross_run_children
                    else None,
                    'Fingerprint': '',
                },
            }
        )
        unresolved.append(
            {
                'source': source_ref,
                'fields': [
                    'create_time_since_epoch',
                    'last_update_time_since_epoch',
                    'execution_properties.image',
                    *(
                        ['execution_properties.cached_execution_id']
                        if has_cached_reference and not cached_task_id
                        else []
                    ),
                    'execution_properties.total_dag_tasks',
                ],
                'reason': 'Exact native storage for remaining execution metadata and millisecond times is not specified',
            }
        )

    tasks = [row['fields'] for row in expected['tasks']]
    project_stale_dag_states(
        expected['tasks'], execution_rows, types, runs, exec_props
    )
    scope_parents = {task['UUID']: task['ParentTaskUUID'] for task in tasks}
    if cross_run_children:
        scope_parents.update(
            detached_task_scopes(
                specs,
                tasks,
                {identity('execution', child) for child in cross_run_children},
                verified_roots,
            )
        )
    task_spec = pipeline_task_spec(specs, tasks, scope_parents, verified_roots)
    project_parameters(
        runs,
        tasks,
        {
            identity('execution', key): props
            for key, props in exec_props.items()
        },
        scope_parents,
        task_spec,
    )
    for row in expected['tasks']:
        pending = [
            f'execution_properties.{direction}'
            for direction, column in PARAMETER_COLUMNS.items()
            if any(
                'type' not in entry for entry in row['fields'].get(column, [])
            )
        ]
        if pending:
            unresolved.append(
                {
                    'source': row['source'],
                    'fields': pending,
                    'reason': 'Parameter values are preserved but some I/O types or producer links are unverified',
                }
            )

    tasks_by_uuid = {
        row['target_uuid']: row['fields'] for row in expected['tasks']
    }
    for row in legacy_tasks:
        source_ref = f'kfp.tasks[UUID={row["UUID"]}]'
        if not row['MLMDExecutionID']:
            expected['skips'].append(
                {
                    'source': source_ref,
                    'run_uuid': row['RunUUID'],
                    'reason': 'Workflow report stays in the saved run manifest',
                    'severity': 'info',
                }
            )
            continue
        reason = namespace_conflicts.get(row['UUID'])
        if reason:
            LOGGER.warning('%s: %s', source_ref, reason)
        else:
            target_id = identity('execution', int(row['MLMDExecutionID']))
            task = tasks_by_uuid.get(target_id)
            if task is None or task['RunUUID'] != row['RunUUID']:
                reason = 'cache row has no eligible execution in the same run'
        if reason:
            expected['skips'].append(
                {
                    'source': source_ref,
                    'run_uuid': row['RunUUID'],
                    'reason': reason,
                    'severity': 'warning',
                }
            )
            continue
        expected['old_task_aliases'].append(
            {
                'source': source_ref,
                'target_uuid': target_id,
                'disposition': 'covered_by_mlmd_execution',
            }
        )
    return TaskProjection(
        tasks_by_uuid=tasks_by_uuid,
        scope_parents=scope_parents,
        task_spec=task_spec,
        skip_severities=skip_severities,
        cache_rows=cache_rows,
    )


def project_stale_dag_states(
    projected_tasks: list[dict],
    executions: dict,
    types: dict,
    runs: dict,
    exec_props: dict,
) -> None:
    children = defaultdict(list)
    for row in projected_tasks:
        task = row['fields']
        children[task['ParentTaskUUID']].append(task)
    pending = {}
    for execution_id, execution in executions.items():
        if (
            execution['last_known_state'] == 2
            and types[execution['type_id']] == 'system.DAGExecution'
        ):
            props = exec_props[execution_id]
            pending[identity('execution', execution_id)] = property_value(
                props,
                'iteration_count'
                if 'iteration_count' in props
                else 'total_dag_tasks',
            )

    def resolve(task: dict) -> int:
        count = pending.pop(task['UUID'], None)
        if (
            task['State'] != 1
            or task['ParentTaskUUID'] is None
            or runs[task['RunUUID']]['State'] not in ('SUCCEEDED', 'FAILED')
            or type(count) is not int
            or count <= 0
            or len(children[task['UUID']]) != count
        ):
            return task['State']
        states = {resolve(child) for child in children[task['UUID']]}
        if states <= {2, 3, 4, 5}:
            if 4 in states:
                task['State'] = 4
            elif states == {5}:
                task['State'] = 5
            elif states == {3}:
                task['State'] = 3
            else:
                task['State'] = 2
        return task['State']

    for row in projected_tasks:
        resolve(row['fields'])


def project_artifacts(
    mlmd: dict,
    types: dict[int, str],
    contexts: dict[int, dict],
    runs: dict[str, dict],
    artifact_props: dict[int, dict],
    tasks_by_uuid: dict[str, dict],
    expected: dict,
    unresolved: list[dict],
) -> None:
    """Project artifacts with verified run ownership and expand scalar
    metrics."""
    # Use retained execution owners before applying the single-user namespace.
    event_namespaces = defaultdict(set)
    for event in mlmd['events']:
        task = tasks_by_uuid.get(identity('execution', event['execution_id']))
        if task is not None:
            event_namespaces[event['artifact_id']].add(
                runs[task['RunUUID']]['Namespace']
            )
    artifact_contexts = defaultdict(list)
    for attribution in mlmd['attributions']:
        context = contexts[attribution['context_id']]
        if (
            types[context['type_id']] == 'system.PipelineRun'
            and context['name'] in runs
        ):
            artifact_contexts[attribution['artifact_id']].append(context)
    context_namespaces = {
        prop['context_id']: prop['string_value']
        for prop in mlmd['context_properties']
        if prop['name'] == 'namespace' and prop['is_custom_property']
    }
    for row in mlmd['artifacts']:
        source_ref = artifact_source(row['id'])
        props = artifact_props[row['id']]
        namespaces = event_namespaces[row['id']]
        reason = None
        if not namespaces:
            for context in artifact_contexts[row['id']]:
                namespace = runs[context['name']]['Namespace']
                source_namespace = context_namespaces.get(context['id'])
                if source_namespace and source_namespace not in (
                    '-',
                    namespace,
                ):
                    reason = 'MLMD artifact run context namespace differs from its KFP run'
                    break
                namespaces.add(namespace)
                if len(namespaces) > 1:
                    break
        if reason is None:
            if len(namespaces) > 1:
                reason = 'source artifact spans KFP namespaces'
            elif not namespaces:
                reason = 'no verified KFP run owns the artifact by direct attribution'
        if reason is not None:
            expected['skips'].append(
                {
                    'source': source_ref,
                    'reason': reason,
                    'severity': 'warning',
                }
            )
            continue
        uri = row['uri']
        uri_hash = (
            hashlib.sha256(uri.encode('utf-8')).hexdigest() if uri else ''
        )
        type_id = row['type_id']
        kind = types.get(type_id)
        artifact_type = ARTIFACT_TYPES.get(kind)
        if artifact_type is None:
            reason = (
                f'missing artifact type definition: type_id={type_id}'
                if kind is None
                else f'unknown artifact type: {kind}'
            )
            LOGGER.warning('%s: %s', source_ref, reason)
            expected['skips'].append(
                {
                    'source': source_ref,
                    'reason': reason,
                    'severity': 'warning',
                }
            )
            continue
        scalar_names = sorted(
            name
            for name, prop in props.items()
            if kind == 'system.Metrics' and prop['kind'] in ('int', 'double')
        )
        metrics = [name for name in scalar_names if name != '']
        if kind == 'system.Metrics' and not metrics:
            expected['skips'].append(
                {
                    'source': source_ref,
                    'reason': 'metrics artifact has no named scalar numeric property'
                    if scalar_names
                    else 'metrics artifact has no scalar numeric property',
                    'severity': 'warning',
                }
            )
            continue
        if '' in scalar_names:
            expected['skips'].append(
                {
                    'source': unnamed_metric_ref(row['id']),
                    'reason': 'scalar metric name is empty',
                    'severity': 'warning',
                }
            )
        targets = metrics if kind == 'system.Metrics' else [None]
        for index, metric in enumerate(targets):
            target_id = (
                identity('artifact', row['id'])
                if index == 0
                else identity('artifact', f'{row["id"]}:metric:{metric}')
            )
            metadata = {
                name: value['value']
                for name, value in props.items()
                if name not in ('display_name', *scalar_names)
            }
            if index == 0:
                metadata.update(
                    {name: props[name]['value'] for name in metrics[1:]}
                )
            expected['artifacts'].append(
                {
                    'source': source_ref,
                    'target_uuid': target_id,
                    'metric_name': metric,
                    'fields': {
                        'UUID': target_id,
                        'Namespace': '',  # Native writes in this single-user capture.
                        'Type': artifact_type,
                        'URI': uri,
                        'URIHash': uri_hash,
                        'CreatedAtInSec': row['create_time_since_epoch']
                        // 1000,
                        'LastUpdateInSec': row['last_update_time_since_epoch']
                        // 1000,
                        'Name': metric
                        or property_value(props, 'display_name', '')
                        or row['name']
                        or '',
                        'Metadata': metadata,
                        'NumberValue': property_value(props, metric)
                        if metric
                        else None,
                    },
                }
            )
        unresolved.append(
            {
                'source': source_ref,
                'fields': [
                    'create_time_since_epoch',
                    'last_update_time_since_epoch',
                    'name',
                    'external_id',
                    'state',
                ],
                'reason': 'Exact native storage for original MLMD artifact fields and millisecond times is not specified',
            }
        )


def project_artifact_links(
    mlmd: dict,
    exec_props: dict[int, dict],
    tasks: TaskProjection,
    expected: dict,
    unresolved: list[dict],
) -> set[int]:
    """Project validated event links between retained tasks and artifacts."""
    artifact_ids = {row['target_uuid'] for row in expected['artifacts']}
    paths = defaultdict(list)
    for path in mlmd['event_paths']:
        paths[path['event_id']].append(path)
    output_attempts = {}
    for execution in mlmd['executions']:
        props = exec_props[execution['id']]
        marker = property_value(props, 'output_artifact_pod_uid')
        if (
            execution['last_known_state'] == 3
            and isinstance(marker, str)
            and marker
        ):
            output_attempts[execution['id']] = (
                marker if marker == property_value(props, 'pod_uid') else ''
            )

    event_keys = {}
    rejected_attempts = {}
    selected_artifacts = defaultdict(set)
    unverified_outputs = set()
    for row in mlmd['events']:
        event_id, execution_id = row['id'], row['execution_id']
        steps = paths.get(event_id, [])
        is_output = row['type'] == MLMD_OUTPUT
        if not steps or any(
            step['is_index_step'] or not step['step_key'] for step in steps
        ):
            continue
        key = steps[0]['step_key']
        if len(steps) != 1 and not (is_output and len(steps) == 2):
            continue
        if is_output:
            attempt = steps[1]['step_key'] if len(steps) == 2 else ''
            selected = output_attempts.get(execution_id)
            if selected is not None and attempt != selected:
                rejected_attempts[event_id] = (
                    'output belongs to a superseded attempt'
                )
                continue
            if selected is None and attempt:
                rejected_attempts[event_id] = (
                    'published output attempt is unverified'
                )
                unverified_outputs.add(execution_id)
                continue
            if selected is not None:
                selected_artifacts[execution_id, key].add(row['artifact_id'])
        event_keys[event_id] = key
    ambiguous_outputs = {
        slot for slot, ids in selected_artifacts.items() if len(ids) > 1
    }
    unverified_outputs.update(
        execution_id for execution_id, _ in ambiguous_outputs
    )
    inputs = set()
    outputs = set()
    for row in mlmd['events']:
        key = event_keys.get(row['id'])
        if (
            row['type'] not in (MLMD_INPUT, MLMD_OUTPUT)
            or key is None
            or len(key) > ARTIFACT_KEY_MAX_CHARS
            or row['type'] == MLMD_OUTPUT
            and (row['execution_id'], key) in ambiguous_outputs
        ):
            continue
        task = tasks.tasks_by_uuid.get(
            identity('execution', row['execution_id'])
        )
        artifact_id = identity('artifact', row['artifact_id'])
        if task is not None and row['id'] in rejected_attempts:
            reason = rejected_attempts[row['id']]
        elif task is None or artifact_id not in artifact_ids:
            continue
        if row['type'] == MLMD_INPUT:
            inputs.add((task['UUID'], key, artifact_id))
        else:
            outputs.add(
                (
                    task['RunUUID'],
                    tasks.scope_parents[task['UUID']],
                    task['Name'],
                    key,
                    artifact_id,
                )
            )
    seen_link_ids = set()
    for row in mlmd['events']:
        source_ref = f'mlmd.events[id={row["id"]}]'
        task_id = identity('execution', row['execution_id'])
        task = tasks.tasks_by_uuid.get(task_id)
        artifact_id = identity('artifact', row['artifact_id'])
        key = event_keys.get(row['id'])
        event_type = row['type']
        link_type = OUTPUT if event_type == MLMD_OUTPUT else TASK_OUTPUT_INPUT
        reason = None
        if task is None or artifact_id not in artifact_ids:
            reason = 'dependent execution or artifact was skipped'
        elif event_type not in (MLMD_INPUT, MLMD_OUTPUT):
            reason = f'unsupported artifact event type: {event_type}'
        elif key is None:
            reason = 'artifact event path must contain one nonempty named step'
        elif len(key) > ARTIFACT_KEY_MAX_CHARS:
            reason = 'artifact key exceeds native width'
        elif (
            event_type == MLMD_OUTPUT
            and (row['execution_id'], key) in ambiguous_outputs
        ):
            reason = 'published output attempt has multiple artifacts for the same key'
        elif event_type == MLMD_INPUT:
            spec, _ = tasks.task_spec(task_id)
            binding = spec.get('inputs', {}).get('artifacts', {}).get(key, {})
            if 'componentInputArtifact' in binding:
                link_type = COMPONENT_INPUT
                parent_input = (
                    task['ParentTaskUUID'],
                    binding['componentInputArtifact'],
                    artifact_id,
                )
                if parent_input not in inputs:
                    reason = (
                        'artifact input has no verified parent component input'
                    )
            else:
                upstream = binding.get('taskOutputArtifact', {})
                if (
                    upstream.get('producerTask') == task['Name']
                    or (
                        task['RunUUID'],
                        tasks.scope_parents[task_id],
                        upstream.get('producerTask'),
                        upstream.get('outputArtifactKey'),
                        artifact_id,
                    )
                    not in outputs
                ):
                    reason = 'artifact input has no verified upstream output'
        if reason is not None:
            expected['skips'].append(
                {
                    'source': source_ref,
                    'reason': reason,
                    'severity': tasks.skip_severities.get(
                        row['execution_id'], 'warning'
                    ),
                }
            )
            continue
        fields = {
            'TaskID': task_id,
            'ArtifactID': artifact_id,
            'RunUUID': task['RunUUID'],
            'Type': link_type,
            'ArtifactKey': key,
        }
        if event_type == MLMD_OUTPUT:
            iteration = exec_props[row['execution_id']].get(
                'iteration_index', {}
            )
            if iteration.get('kind') == 'int' and iteration['value'] >= 0:
                index = iteration['value']
                fields.update(
                    Type=ITERATOR_OUTPUT,
                    Iteration=index,
                    Producer={
                        'taskName': task['Name'],
                        'iteration': str(index),
                    },
                )
        target_id = edge_identity(
            artifact_id,
            task_id,
            fields['Type'],
            fields.get('Iteration', -1),
            key,
        )
        if target_id in seen_link_ids:
            expected['skips'].append(
                {
                    'source': source_ref,
                    'reason': 'equivalent event already produced the same native link',
                    'severity': 'warning',
                }
            )
            continue
        seen_link_ids.add(target_id)
        fields['UUID'] = target_id
        expected['artifact_tasks'].append(
            {
                'source': source_ref,
                'target_uuid': target_id,
                'fields': fields,
            }
        )
        unresolved.append(
            {
                'source': source_ref,
                'fields': ['milliseconds_since_epoch'],
                'reason': 'Native event time is not specified',
            }
        )
    return unverified_outputs


def cache_backfill_expectations(
    expected: dict,
    runs: dict,
    specs: dict,
    task_spec: Callable[[str], tuple[dict, dict]],
    exec_props: dict,
    mlmd: dict,
    cache_rows: dict,
    unverified_outputs: set[int],
) -> list[dict]:
    links = defaultdict(list)
    for row in expected['artifact_tasks']:
        links[row['fields']['TaskID']].append(row['fields'])
    artifact_ids = {
        identity('artifact', row['id']): str(row['id'])
        for row in mlmd['artifacts']
    }
    workspace_artifacts = {
        identity('artifact', row['artifact_id'])
        for row in mlmd['artifact_properties']
        if row['name'] == '_kfp_workspace'
    }
    executions = {
        identity('execution', row['id']): row for row in mlmd['executions']
    }

    @cache
    def workflow(run_id: str) -> dict:
        return (
            yaml.safe_load(runs[run_id]['WorkflowRuntimeManifest'] or '') or {}
        )

    @cache
    def publish_logs(run_id: str) -> bool | None:
        for template in workflow(run_id).get('spec', {}).get('templates', []):
            if template.get('name') == 'system-container-driver':
                args = template.get('container', {}).get('args', [])
                if args.count('--publish_logs') == 1:
                    index = args.index('--publish_logs') + 1
                    if index < len(args) and args[index] in ('true', 'false'):
                        return args[index] == 'true'
        return None

    @cache
    def driver_configs(run_id: str) -> dict:
        configs = defaultdict(list)
        for node in (
            workflow(run_id).get('status', {}).get('nodes', {}).values()
        ):
            if (
                node.get('templateName') != 'system-container-driver'
                or node.get('type') != 'Pod'
                or node.get('phase') != 'Succeeded'
            ):
                continue
            execution_id = launcher_execution_id(node)
            if execution_id is None:
                continue
            params = {
                param['name']: param.get('value')
                for param in node.get('inputs', {}).get('parameters', [])
            }
            configs[execution_id].append(params.get('kubernetes-config'))
        return configs

    results = []
    requests = []
    pending = []
    for row in expected['tasks']:
        task = row['fields']
        task_id = task['UUID']
        execution = executions[task_id]
        props = exec_props[execution['id']]
        captured = property_value(props, 'cache_fingerprint', '')
        if (
            execution['last_known_state'] != 3
            or not captured
            or property_value(props, 'cached_execution_id')
        ):
            continue
        result = {'source': row['source'], 'target_uuid': task_id}
        results.append(result)
        if execution['id'] in unverified_outputs:
            result['reason'] = 'producer output attempt is unverified'
            continue
        run_id = task['RunUUID']
        cache_row = cache_rows.get((execution['id'], run_id))
        if not cache_row or cache_row['Fingerprint'] != captured:
            result['reason'] = (
                'producer cache row does not verify the captured fingerprint'
            )
            continue
        spec = specs[run_id]
        pipeline_name = spec.get('pipelineInfo', {}).get('name')
        if (
            not pipeline_name
            or cache_row['PipelineName'] != f'pipeline/{pipeline_name}'
        ):
            result['reason'] = 'producer pipeline identity is unverified'
            continue
        configs = driver_configs(run_id).get(str(execution['id']), [])
        if not configs or not all(map(has_no_pvc_mounts, configs)):
            result['reason'] = 'Kubernetes driver configuration is unverified'
            continue
        spec_task, component = task_spec(task_id)
        request, reason = cache_fingerprint_request(
            task,
            spec,
            spec_task,
            component,
            props,
            links[task_id],
            artifact_ids,
            workspace_artifacts,
            publish_logs(run_id),
        )
        if reason:
            result['reason'] = reason
        else:
            request['captured'] = captured
            requests.append(request)
            pending.append(result)

    if requests:
        completed = subprocess.run(
            ['go', 'run', './fixturetools/cmd/cachefingerprints'],
            cwd=Path(__file__).resolve().parents[1],
            input=json.dumps(requests),
            capture_output=True,
            text=True,
            check=False,
        )
        if completed.returncode:
            raise RuntimeError(completed.stderr)
        for result, fingerprint in zip(
            pending, json.loads(completed.stdout), strict=True
        ):
            if fingerprint:
                result['native_fingerprint'] = fingerprint
            else:
                result['reason'] = (
                    'recomputed KFP 2.18 fingerprint does not match'
                )
    return results


def launcher_execution_id(node: dict) -> str | None:
    value = next(
        (
            param.get('value')
            for param in node.get('outputs', {}).get('parameters', [])
            if param.get('name') == 'pod-spec-patch'
        ),
        None,
    )
    if not isinstance(value, str):
        return None
    try:
        patch = json.loads(value)
    except json.JSONDecodeError:
        return None
    if not isinstance(patch, dict) or not isinstance(
        patch.get('containers'), list
    ):
        return None
    main = [
        container
        for container in patch['containers']
        if isinstance(container, dict) and container.get('name') == 'main'
    ]
    if len(main) != 1:
        return None
    command = main[0].get('command')
    if (
        not isinstance(command, list)
        or command[:1] != ['/kfp-launcher/launch']
        or '--' not in command
    ):
        return None
    # Only launcher flags before the user command identify the execution.
    flags = command[1 : command.index('--')]
    if flags.count('--execution_id') != 1:
        return None
    index = flags.index('--execution_id') + 1
    execution_id = flags[index] if index < len(flags) else None
    if isinstance(execution_id, str) and re.fullmatch(
        r'[1-9][0-9]*', execution_id
    ):
        return execution_id
    return None


def has_no_pvc_mounts(value: str | None) -> bool:
    if value == '':
        return True
    if not isinstance(value, str):
        return False
    try:
        config = json.loads(value)
    except json.JSONDecodeError:
        return False
    if not isinstance(config, dict):
        return False
    # Only PVC mounts from this config contribute names to the cache key.
    mounts = [config[key] for key in ('pvcMount', 'pvc_mount') if key in config]
    return not mounts or (len(mounts) == 1 and mounts[0] in (None, []))


def cache_fingerprint_request(
    task: dict,
    spec: dict,
    spec_task: dict,
    component: dict,
    props: dict,
    links: list,
    artifact_ids: dict,
    workspace_artifacts: set,
    publish_logs: bool | None,
) -> tuple[dict, str]:
    caching = spec_task.get('cachingOptions', {})
    if caching.get('cacheKey'):
        return {}, 'custom cache key'
    if not caching.get('enableCache'):
        return {}, 'automatic caching is unverified'
    deployment = spec.get('deploymentSpec', {})
    container = (
        deployment.get('executors', {})
        .get(component.get('executorLabel'), {})
        .get('container')
    )
    pipeline_name = spec.get('pipelineInfo', {}).get('name')
    if (
        task['Type'] != 2
        or not container
        or not pipeline_name
        or publish_logs is None
    ):
        return {}, 'driver inputs are unavailable'
    encoded = property_value(props, 'inputs')
    if encoded is None:
        return {}, 'resolved parameters are unavailable'
    values = MessageToDict(decode_execution_parameters(encoded))
    if any(
        isinstance(value, str)
        and ('/kfp-workspace' in value or '{{$.workspace_path}}' in value)
        for value in values.values()
    ):
        return {}, 'workspace driver inputs are unverified'

    legacy_artifacts = {}
    native_artifacts = {}
    output_artifacts = defaultdict(set)
    for link in links:
        key, artifact_id = link['ArtifactKey'], link['ArtifactID']
        if link['Type'] in (OUTPUT, ITERATOR_OUTPUT):
            output_artifacts[key].add(artifact_id)
        elif (
            key in legacy_artifacts
            or artifact_id not in artifact_ids
            or artifact_id in workspace_artifacts
        ):
            return {}, 'input artifact identity is unverified'
        else:
            legacy_artifacts[key] = {
                'artifacts': [{'name': artifact_ids[artifact_id]}]
            }
            native_artifacts[key] = {'artifacts': [{'artifactId': artifact_id}]}

    definitions = component.get('outputDefinitions', {})
    artifacts = dict(definitions.get('artifacts', {}))
    if publish_logs:
        artifacts['executor-logs'] = {
            'artifactType': {'schemaTitle': 'system.Artifact'}
        }
    parameters = definitions.get('parameters', {})
    for key, definition in artifacts.items():
        members = output_artifacts[key]
        is_list = definition.get('isArtifactList', False)
        if not members:
            if is_list:
                return (
                    {},
                    f'producer artifact list output {key!r} has no verified members',
                )
            return {}, f'producer artifact output {key!r} is missing'
        if len(members) > 1:
            if is_list:
                # Captured event paths identify the key but carry no list position.
                return (
                    {},
                    f'producer artifact list output {key!r} has unverified order',
                )
            return (
                {},
                f'producer singleton artifact output {key!r} has multiple artifacts',
            )
    if parameters:
        encoded = property_value(props, 'outputs')
        if encoded is None:
            return {}, 'producer parameter outputs are incomplete'
        values_out = decode_execution_parameters(encoded)
        if not parameters.keys() <= values_out.fields.keys():
            return {}, 'producer parameter outputs are incomplete'
    outputs = {
        'artifacts': {
            key: {
                'artifacts': [
                    {
                        'name': key,
                        'type': artifact['artifactType'],
                        **(
                            {'metadata': artifact['metadata']}
                            if 'metadata' in artifact
                            else {}
                        ),
                    }
                ]
            }
            for key, artifact in artifacts.items()
        },
        'parameters': {key: {} for key in parameters},
    }

    return {
        'pipelineName': pipeline_name,
        'legacy': {
            'inputs': {
                'parameterValues': values,
                'artifacts': legacy_artifacts,
            },
            'outputs': outputs,
        },
        'native': {
            'inputs': {
                'parameterValues': values,
                'artifacts': native_artifacts,
            },
            'outputs': outputs,
        },
        'outputs': definitions,
        'container': container,
    }, ''


def dispositions(source: dict, expected: dict) -> list[dict]:
    result = []
    skip_reasons = {
        item['source']: item['reason'] for item in expected['skips']
    }
    type_names = {row['id']: row['name'] for row in source['mlmd']['types']}
    artifact_types = {
        row['id']: type_names.get(row['type_id'])
        for row in source['mlmd']['artifacts']
    }
    artifact_props = property_index(
        source['mlmd']['artifact_properties'], 'artifact_id'
    ).custom
    primary_refs = {
        identity('artifact', row['id']): artifact_source(row['id'])
        for row in source['mlmd']['artifacts']
    }
    artifact_targets = set()
    artifact_fields = {}
    for artifact in expected['artifacts']:
        target_id = artifact['target_uuid']
        fields = artifact['fields']
        selectors = [f'expected.artifacts[UUID={target_id}]']
        if artifact['source'] == primary_refs.get(target_id):
            selectors.append(f'expected.artifacts[source={artifact["source"]}]')
            artifact_fields[target_id] = fields
        for selector in selectors:
            artifact_targets.add(f'{selector}.source')
            artifact_targets.update(
                f'{selector}.fields.{key}' for key in fields
            )
            artifact_targets.update(
                f'{selector}.fields.Metadata.{key}'
                for key in fields.get('Metadata', {})
            )
    metric_ids = {
        (row['source'], row['metric_name']): row['target_uuid']
        for row in expected['artifacts']
        if row['metric_name'] is not None
    }
    execution_states = {
        row['id']: row['last_known_state']
        for row in source['mlmd']['executions']
    }
    task_aliases = {
        row['source']: row['target_uuid']
        for row in expected['old_task_aliases']
    }
    task_fields = {
        row['target_uuid']: row['fields'] for row in expected['tasks']
    }
    cache_rows = unique_cache_rows(
        [
            row
            for row in source['kfp']['tasks']
            if f'kfp.tasks[UUID={row["UUID"]}]' in task_aliases
        ]
    )
    roots_with_run_state = {}
    roots_missing_cache_finish = set()
    for execution_id, source_state in execution_states.items():
        task = task_fields.get(identity('execution', execution_id))
        if (
            task
            and task['Type'] == 1
            and source_state == 2
            and task['State'] in (2, 4)
        ):
            run_id = task['RunUUID']
            roots_with_run_state[run_id] = task
            cache_row = cache_rows.get((execution_id, run_id), {})
            if not cache_row.get('FinishedTimestamp'):
                roots_missing_cache_finish.add(task['UUID'])
    cross_run_parents = {
        (row['source'], row['reason']) for row in expected['diagnostics']
    }
    event_links = {row['source']: row for row in expected['artifact_tasks']}
    first_event_paths = {
        row['event_id']: row for row in reversed(source['mlmd']['event_paths'])
    }
    for section, tables in source.items():
        for table, rows in tables.items():
            for index, row in enumerate(rows):
                key = row.get('id', row.get('UUID', index))
                owner = f'{section}.{table}[{key}]'
                for field in row:
                    path = f'{owner}.{field}'
                    targets = []
                    reason = ''
                    partial = False
                    if table == 'run_details':
                        targets = [
                            f'expected.run_details[UUID={key}].fields.{field}'
                        ]
                        root = roots_with_run_state.get(key)
                        if root and field == 'State':
                            targets.append(
                                f'expected.tasks[UUID={root["UUID"]}].fields.State'
                            )
                        elif (
                            root
                            and field == 'FinishedAtInSec'
                            and row[field]
                            and root['UUID'] in roots_missing_cache_finish
                        ):
                            targets.append(
                                f'expected.tasks[UUID={root["UUID"]}].fields.FinishedInSec'
                            )
                    elif table == 'tasks':
                        task_source = f'kfp.tasks[UUID={key}]'
                        task_id = task_aliases.get(task_source)
                        target_field = {
                            'RunUUID': 'RunUUID',
                            'Namespace': 'Namespace',
                            'Fingerprint': LEGACY_FINGERPRINT_FIELD,
                            'CreatedTimestamp': 'CreatedAtInSec',
                            'StartedTimestamp': 'StartedInSec',
                            'FinishedTimestamp': 'FinishedInSec',
                        }.get(field)
                        if field == 'Payload':
                            reason = 'Checked duplicate of the other captured historical task fields'
                        elif task_id and field in ('UUID', 'MLMDExecutionID'):
                            targets = [
                                f'expected.old_task_aliases[source={task_source}].target_uuid'
                            ]
                        elif task_id and field == 'PodName' and row[field]:
                            cache_key = (
                                int(row['MLMDExecutionID']),
                                row['RunUUID'],
                            )
                            pods = task_fields[task_id].get('Pods', [])
                            if (
                                cache_rows.get(cache_key) is row
                                and pods
                                and pods[0]['name'] == row[field]
                            ):
                                targets = [
                                    f'expected.tasks[UUID={task_id}].fields.Pods[0].name'
                                ]
                            else:
                                reason = 'Legacy cache row did not supply the projected pod name'
                        elif (
                            task_id
                            and target_field
                            and (
                                task_fields[task_id]
                                .get('StatusMetadata', {})
                                .get('customProperties', {})
                                .get('legacy_cache_fingerprint')
                                if field == 'Fingerprint'
                                else task_fields[task_id].get(target_field)
                            )
                            == row[field]
                        ):
                            targets = [
                                f'expected.tasks[UUID={task_id}].fields.{target_field}'
                            ]
                        elif row[field] in ('', 'null', None) or (
                            field == 'State'
                            and row[field] == 'RUNTIME_STATE_UNSPECIFIED'
                        ):
                            reason = 'Legacy cache row carries no value for this field'
                        else:
                            reason = 'Legacy cache field needs an explicit native/API representation'
                    elif table == 'executions':
                        task_id = identity('execution', key)
                        task = task_fields.get(task_id, {})
                        mapped = {
                            'id': 'UUID',
                            'type_id': 'Type',
                            'last_known_state': 'State',
                        }
                        if (
                            field == 'last_known_state'
                            and task
                            and roots_with_run_state.get(task['RunUUID'])
                            is task
                        ):
                            reason = 'Legacy RUNNING root uses the terminal state of its verified run'
                        elif (
                            field == 'last_known_state'
                            and row[field] == 2
                            and task
                            and task['State'] != 1
                        ):
                            reason = 'Legacy RUNNING nested DAG uses verified child states'
                        elif field in mapped:
                            targets = [
                                f'expected.tasks[UUID={task_id}].fields.{mapped[field]}'
                            ]
                        elif (
                            field == 'create_time_since_epoch'
                            and task.get('CreatedAtInSec') == row[field] // 1000
                        ):
                            targets = [
                                f'expected.tasks[UUID={task_id}].fields.CreatedAtInSec'
                            ]
                            partial = True
                            reason = 'Native creation time is seconds; original millisecond precision has no settled destination'
                        elif row[field] is None:
                            reason = 'No source execution value'
                        else:
                            reason = 'Execution field needs an exact native/API representation'
                    elif (
                        table in ('execution_properties', 'artifact_properties')
                        and not row['is_custom_property']
                    ):
                        reason = 'Standard MLMD property has no settled native destination'
                    elif table == 'execution_properties':
                        target_id = identity('execution', row['execution_id'])
                        execution_ref = (
                            f'mlmd.executions[id={row["execution_id"]}]'
                        )
                        mapped = {
                            'task_name': 'Name',
                            'display_name': 'DisplayName',
                            'namespace': 'Namespace',
                            'parent_dag_id': 'ParentTaskUUID',
                            'cache_fingerprint': LEGACY_FINGERPRINT_FIELD,
                            'pod_name': 'Pods[0].name',
                            'pod_uid': 'Pods[0].uid',
                            'cached_execution_id': 'StatusMetadata.customProperties.cached_task_id',
                            'iteration_index': 'TypeAttrs.iterationIndex',
                            'iteration_count': 'TypeAttrs.iterationCount',
                            **PARAMETER_COLUMNS,
                        }
                        native = task_fields.get(target_id, {})
                        present = {
                            **{
                                name: column in native
                                for name, column in PARAMETER_COLUMNS.items()
                            },
                            'pod_name': bool(native.get('Pods'))
                            and native['Pods'][0]['name']
                            == typed_property(row)['value'],
                            'pod_uid': bool(
                                native.get('Pods')
                                and native['Pods'][0].get('uid')
                            ),
                            'cache_fingerprint': bool(
                                native.get('StatusMetadata', {})
                                .get('customProperties', {})
                                .get('legacy_cache_fingerprint')
                            ),
                            'cached_execution_id': 'cached_task_id'
                            in native.get('StatusMetadata', {}).get(
                                'customProperties', {}
                            ),
                            'iteration_index': 'iterationIndex'
                            in native.get('TypeAttrs', {}),
                            'iteration_count': 'iterationCount'
                            in native.get('TypeAttrs', {}),
                        }
                        if row[
                            'name'
                        ] == 'cache_fingerprint' and execution_states[
                            row['execution_id']
                        ] not in (3, 5):
                            reason = 'Fingerprint excluded because execution is neither COMPLETE nor CACHED'
                        elif field == 'execution_id':
                            targets = [
                                f'expected.tasks[UUID={target_id}].source'
                            ]
                        elif (
                            row['name'] == 'parent_dag_id'
                            and field in ('name', 'int_value')
                            and execution_ref not in skip_reasons
                        ):
                            parent = row['int_value']
                            actual_parent = native.get('ParentTaskUUID')
                            expected_parent = (
                                identity('execution', parent)
                                if parent
                                else None
                            )
                            if not parent and native and actual_parent is None:
                                reason = 'No source parent reference'
                            elif (
                                (
                                    execution_ref,
                                    f'ignored cross-run parent execution:{parent}',
                                )
                                in cross_run_parents
                                and native
                                and actual_parent is None
                            ):
                                reason = 'Ignored cross-run parent reference'
                            elif (
                                expected_parent is not None
                                and expected_parent == actual_parent
                                and task_fields.get(expected_parent, {}).get(
                                    'RunUUID'
                                )
                                == native['RunUUID']
                            ):
                                targets = [
                                    f'expected.tasks[UUID={target_id}].fields.ParentTaskUUID'
                                ]
                            else:
                                raise ValueError(
                                    f'{path} has invalid ParentTaskUUID '
                                    f'{actual_parent!r} for source parent {parent}'
                                )
                        elif (
                            field
                            in (
                                'name',
                                'int_value',
                                'double_value',
                                'string_value',
                                'bool_value',
                            )
                            and row['name'] in mapped
                            and present.get(row['name'], True)
                            and row[field] is not None
                        ):
                            column = mapped[row['name']]
                            targets = [
                                f'expected.tasks[UUID={target_id}].fields.{column}'
                            ]
                            if row['name'] in PARAMETER_COLUMNS and any(
                                'type' not in entry for entry in native[column]
                            ):
                                partial = True
                                reason = 'Parameter values are preserved but some I/O types or producer links are unverified'
                        elif row[field] is None:
                            reason = 'Unused slot in the typed execution-property record'
                        else:
                            reason = 'Typed execution property needs an exact native/API representation'
                    elif table == 'artifacts':
                        artifact_ref = artifact_source(key)
                        mapped = {
                            'id': 'UUID',
                            'type_id': 'Type',
                            'uri': 'URI',
                            'create_time_since_epoch': 'CreatedAtInSec',
                            'last_update_time_since_epoch': 'LastUpdateInSec',
                        }
                        if field in mapped:
                            targets = [
                                f'expected.artifacts[source={artifact_ref}].fields.{mapped[field]}'
                            ]
                            if field == 'uri':
                                targets.append(
                                    f'expected.artifacts[source={artifact_ref}].fields.URIHash'
                                )
                            if field.endswith('_since_epoch'):
                                partial = True
                                reason = 'Native artifact times are seconds; original millisecond precision has no settled destination'
                        elif (
                            field == 'name'
                            and row[field]
                            and artifact_types[key] != 'system.Metrics'
                            and not property_value(
                                artifact_props[key], 'display_name'
                            )
                        ):
                            targets = [
                                f'expected.artifacts[source={artifact_ref}].fields.Name'
                            ]
                        elif row[field] is None:
                            reason = 'No source artifact value'
                        else:
                            reason = 'Artifact field needs an exact native/API representation'
                    elif table == 'artifact_properties':
                        prop = row['name']
                        artifact_ref = artifact_source(row['artifact_id'])
                        primary_id = identity('artifact', row['artifact_id'])
                        primary = artifact_fields.get(primary_id, {})
                        if field == 'artifact_id':
                            targets = [
                                f'expected.artifacts[source={artifact_ref}].source'
                            ]
                        elif prop == 'display_name' and field in (
                            'name',
                            'string_value',
                        ):
                            if (
                                artifact_types[row['artifact_id']]
                                == 'system.Metrics'
                            ):
                                reason = (
                                    'Metric names come from scalar properties'
                                )
                            else:
                                targets = [
                                    f'expected.artifacts[source={artifact_ref}].fields.Name'
                                ]
                        elif (
                            artifact_types[row['artifact_id']]
                            == 'system.Metrics'
                            and typed_property(row)['kind'] in ('int', 'double')
                            and field in ('name', 'int_value', 'double_value')
                            and row[field] is not None
                        ):
                            metric_id = metric_ids.get((artifact_ref, prop))
                            if metric_id is not None:
                                targets = [
                                    f'expected.artifacts[UUID={metric_id}].fields.NumberValue'
                                ]
                            if prop in primary.get('Metadata', {}):
                                targets.append(
                                    f'expected.artifacts[source={artifact_ref}].fields.Metadata.{prop}'
                                )
                        elif (
                            prop != 'display_name'
                            and (
                                field == 'name'
                                or field
                                in (
                                    'int_value',
                                    'double_value',
                                    'string_value',
                                    'bool_value',
                                )
                                and row[field] is not None
                            )
                            and typed_property(row)['kind'] != 'unset'
                        ):
                            targets = [
                                f'expected.artifacts[source={artifact_ref}].fields.Metadata.{prop}'
                            ]
                        elif row[field] is None:
                            reason = 'Unused slot in the typed artifact-property record'
                        else:
                            reason = 'Typed artifact property needs an exact native/API representation'
                    elif table == 'events':
                        link = event_links.get(f'mlmd.events[id={key}]')
                        mapped = {
                            'execution_id': 'TaskID',
                            'artifact_id': 'ArtifactID',
                            'type': 'Type',
                        }
                        if link and field in mapped:
                            targets = [
                                f'expected.artifact_tasks[UUID={link["target_uuid"]}].fields.{mapped[field]}'
                            ]
                        elif link and field == 'id':
                            targets = [
                                f'expected.artifact_tasks[UUID={link["target_uuid"]}].source'
                            ]
                        else:
                            reason = 'Event time needs a native representation'
                    elif table == 'event_paths':
                        link = event_links.get(
                            f'mlmd.events[id={row["event_id"]}]'
                        )
                        if link and field == 'event_id':
                            targets = [
                                f'expected.artifact_tasks[UUID={link["target_uuid"]}].source'
                            ]
                        elif (
                            link
                            and first_event_paths[row['event_id']] is row
                            and link['fields']['ArtifactKey'] == row['step_key']
                        ):
                            if field == 'step_key':
                                targets = [
                                    f'expected.artifact_tasks[UUID={link["target_uuid"]}].fields.ArtifactKey'
                                ]
                            else:
                                reason = 'Named path component is represented by ArtifactKey'
                        elif link:
                            reason = (
                                'Output attempt selects the published artifact'
                            )
                        else:
                            reason = 'Indexed or composite event path needs a native representation'
                    elif table in (
                        'types',
                        'contexts',
                        'context_properties',
                        'associations',
                        'attributions',
                        'parent_contexts',
                    ):
                        if table == 'context_properties' and row['name'] in (
                            'pipeline_root',
                            'store_session_info',
                            'resource_name',
                        ):
                            reason = 'Historical context property has no settled native destination'
                        else:
                            reason = {
                                'types': 'Resolve MLMD type ID to source entity kind',
                                'contexts': 'Resolve run and pipeline context ownership',
                                'context_properties': 'Resolve context namespace',
                                'associations': 'Resolve execution to run',
                                'attributions': 'Resolve artifact to namespace and run',
                                'parent_contexts': 'Validate pipeline/run context hierarchy',
                            }[table]
                    else:
                        raise AssertionError(path)
                    source_ref = f'{section}.{table}[id={key}]'
                    if table in (
                        'execution_properties',
                        'artifact_properties',
                        'event_paths',
                    ):
                        owner_table, owner_id = {
                            'execution_properties': (
                                'executions',
                                row.get('execution_id'),
                            ),
                            'artifact_properties': (
                                'artifacts',
                                row.get('artifact_id'),
                            ),
                            'event_paths': ('events', row.get('event_id')),
                        }[table]
                        source_ref = f'mlmd.{owner_table}[id={owner_id}]'
                        if (
                            table == 'artifact_properties'
                            and row['is_custom_property']
                            and row['name'] == ''
                        ):
                            metric_ref = unnamed_metric_ref(owner_id)
                            if metric_ref in skip_reasons:
                                source_ref = metric_ref
                    elif table in (
                        'context_properties',
                        'associations',
                        'attributions',
                        'parent_contexts',
                    ):
                        source_ref = f'mlmd.contexts[id={row["context_id"]}]'
                    elif table == 'tasks':
                        source_ref = task_source
                    if source_ref in skip_reasons:
                        status = 'skip'
                        targets = []
                        reason = skip_reasons[source_ref]
                    else:
                        status = (
                            'redundant'
                            if table == 'tasks' and field == 'Payload'
                            else 'skip'
                            if table == 'execution_properties'
                            and row['is_custom_property']
                            and row['name'] == 'cache_fingerprint'
                            and execution_states[row['execution_id']]
                            not in (3, 5)
                            else 'mapped_pending_design'
                            if partial
                            else 'mapped'
                            if targets
                            else 'pending_design'
                            if 'needs' in reason or 'no settled' in reason
                            else 'lookup_only'
                        )
                    for target in targets:
                        if (
                            target.startswith('expected.artifacts[')
                            and target not in artifact_targets
                        ):
                            raise ValueError(
                                f'{path} has unresolved artifact target {target}'
                            )
                    result.append(
                        {
                            'source': path,
                            'status': status,
                            'targets': targets,
                            'reason': reason,
                        }
                    )
    return result


def write_or_check(name: str, content: str, check: bool) -> None:
    path = FIXTURE_DIR / name
    if check:
        if path.read_text() != content:
            raise SystemExit(f'{name} differs from the generated fixture')
    else:
        path.write_text(content)


def main() -> None:
    check = sys.argv[1:] == ['--check']
    if sys.argv[1:] and not check:
        raise SystemExit('usage: build_migration_fixture.py [--check]')
    source = source_from_sql()
    expected, unresolved = build_expected(source, verify_cache=True)
    contract = {
        'format_version': 1,
        'contract_status': 'provisional_due_to_unresolved_fields',
        'design_conflicts': [],
        'source': source,
        'expected': expected,
        'dispositions': dispositions(source, expected),
        'unresolved': unresolved,
        'assertions': {
            'target_counts_status': 'provisional',
            'counts': {
                'source': {
                    f'{section}.{table}': len(rows)
                    for section, tables in source.items()
                    for table, rows in tables.items()
                },
                'target': {
                    'tasks': len(expected['tasks']),
                    'artifacts': len(expected['artifacts']),
                    'artifact_tasks': len(expected['artifact_tasks']),
                },
            },
            'id_mappings': [
                {'source': row['source'], 'target_uuid': row['target_uuid']}
                for row in expected['tasks'] + expected['old_task_aliases']
            ],
        },
    }
    write_or_check(
        'migration_fixture.json',
        json.dumps(contract, indent=2, sort_keys=True, ensure_ascii=False)
        + '\n',
        check,
    )
    files = (
        'source.sql',
        'workflows.json',
        'api_runs.json',
        'deployment-images.json',
        'install-config.json',
    )
    schema_definitions = sorted(
        (name, body)
        for name, body in SCHEMAS.findall(
            (FIXTURE_DIR / 'source.sql').read_text()
        )
    )
    provenance = {
        'kfp_release': '2.18.0',
        'kfp_commit': '555bfa60a70da88c594960bdacfd78fa7c061043',
        'source_databases': ['mlpipeline', 'metadb'],
        'source_schema_sha256': hashlib.sha256(
            json.dumps(schema_definitions, separators=(',', ':')).encode()
        ).hexdigest(),
        'checksums_sha256': {
            name: hashlib.sha256((FIXTURE_DIR / name).read_bytes()).hexdigest()
            for name in files
        },
        'counts': contract['assertions']['counts'],
        'capture_commands': ['capture_api.py', 'capture_fixture.sh'],
    }
    write_or_check(
        'provenance.json',
        json.dumps(provenance, indent=2, sort_keys=True) + '\n',
        check,
    )


if __name__ == '__main__':
    main()
