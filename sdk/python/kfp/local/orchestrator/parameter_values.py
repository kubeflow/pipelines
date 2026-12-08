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
"""The remote backend's parameter value semantics, for local execution.

The backend holds parameter values as protobuf ``Value`` messages and decodes
JSON with Go. These helpers give local values the same numbers, strings and
text, so selectors, conditions and task inputs behave as they do remotely.
"""

import decimal
import json
import math
import re
from typing import Any, Dict, List, Tuple

from kfp.pipeline_spec import pipeline_spec_pb2

# float64 holds every integer up to this magnitude exactly.
_MAX_EXACT_INTEGER = 2**53
_SURROGATE = re.compile('[\ud800-\udfff]')
# Decoded JSON can only contain a surrogate if its text has a raw surrogate or
# a \uD800-\uDFFF escape.
_POSSIBLE_SURROGATE = re.compile(r'[\ud800-\udfff]|\\u[dD][89a-fA-F]')
# Go's json.Marshal escapes these characters in list and struct text.
_HTML_ESCAPES = {
    '<': '\\u003c',
    '>': '\\u003e',
    '&': '\\u0026',
    '\u2028': '\\u2028',
    '\u2029': '\\u2029',
}
_HTML_ESCAPE = re.compile('[<>&\u2028\u2029]')

_ParameterType = pipeline_spec_pb2.ParameterType
_STRUCT_TYPES = (
    _ParameterType.STRUCT,
    _ParameterType.TASK_FINAL_STATUS,
    _ParameterType.TASK_CONFIG,
)


def load_json(text: str, protojson: bool = False) -> Any:
    """Parses JSON text as the backend's Go decoders do.

    Every number is a float64: NaN, Infinity and numbers outside the
    float64 range are rejected anywhere in the document, and integers
    that float64 can't hold exactly are rounded. By default, this
    follows ``encoding/json``, which decodes ``parseJson`` selections
    and raw loop items: an unpaired UTF-16 surrogate becomes U+FFFD and
    the last of duplicate object keys wins. With ``protojson``, it
    follows the decoding of loop items from a string, which rejects
    both.

    Raises:
        ValueError: If the text is not valid JSON for that decoder.
    """

    def reject_constant(token: str) -> Any:
        raise ValueError(f'Invalid JSON number "{token}".')

    def parse_float(token: str) -> float:
        number = float(token)
        if math.isinf(number):
            raise ValueError(
                f'JSON number {token} is outside the float64 range.'
            )
        return number

    def parse_int(token: str) -> Any:
        number = parse_float(token)
        integer = int(token)
        # Keep -0 as a float, since Go keeps its sign.
        if abs(integer) > _MAX_EXACT_INTEGER or (
            integer == 0 and token.startswith('-')
        ):
            return number
        return integer

    def build_object(pairs: List[Tuple[str, Any]]) -> Dict[str, Any]:
        document = {}
        for key, value in pairs:
            if protojson and key in document:
                raise ValueError(f'Duplicate JSON object key "{key}".')
            document[_replace_surrogates(key, reject=protojson)] = value
        return document

    document = json.loads(
        text,
        parse_constant=reject_constant,
        parse_float=parse_float,
        parse_int=parse_int,
        object_pairs_hook=build_object,
    )
    if _POSSIBLE_SURROGATE.search(text):
        document = _replace_string_surrogates(document, reject=protojson)
    return document


def _replace_surrogates(text: str, reject: bool) -> str:
    """Replaces unpaired surrogates with U+FFFD, or rejects them."""
    if not _SURROGATE.search(text):
        return text
    if reject:
        raise ValueError('JSON text has an unpaired UTF-16 surrogate.')
    return _SURROGATE.sub('\ufffd', text)


def _replace_string_surrogates(document: Any, reject: bool) -> Any:
    """Applies ``_replace_surrogates`` to every string value in a decoded
    document, in place."""
    if isinstance(document, str):
        return _replace_surrogates(document, reject)
    pending = [document] if isinstance(document, (dict, list)) else []
    while pending:
        container = pending.pop()
        for position in _positions(container):
            item = container[position]
            if isinstance(item, str):
                container[position] = _replace_surrogates(item, reject)
            elif isinstance(item, (dict, list)):
                pending.append(item)
    return document


def _positions(container: Any) -> List[Any]:
    """Returns the keys of a dict or the indexes of a list."""
    if isinstance(container, dict):
        return list(container)
    return list(range(len(container)))


def as_float64_numbers(value: Any) -> Any:
    """Returns the value with the numbers the backend would hold.

    The backend stores every number as a float64, so an integer beyond
    2**53 becomes the nearest float64, with ties rounding to even as in
    Python's int to float conversion. Lists and dicts are copied.

    Raises:
        ValueError: If a number is outside the float64 range.
    """
    if not isinstance(value, (dict, list)):
        return _as_float64(value)
    copied = _copy_container(value)
    pending = [copied]
    while pending:
        container = pending.pop()
        for position in _positions(container):
            item = container[position]
            if isinstance(item, (dict, list)):
                item = _copy_container(item)
                pending.append(item)
            container[position] = _as_float64(item)
    return copied


def _copy_container(container: Any) -> Any:
    return dict(container) if isinstance(container, dict) else list(container)


def _as_float64(value: Any) -> Any:
    """Rounds an integer that float64 can't hold exactly."""
    if (
        isinstance(value, int)
        and not isinstance(value, bool)
        and abs(value) > _MAX_EXACT_INTEGER
    ):
        try:
            return float(value)
        except OverflowError as e:
            raise ValueError(
                f'Number {value} is outside the float64 range.'
            ) from e
    return value


def to_text(value: Any) -> str:
    """Returns a parameter value as text, as the backend's PBValueToText does.

    Raises:
        ValueError: If the value is not a parameter value.
    """
    if value is None:
        return ''
    if isinstance(value, str):
        return value
    if isinstance(value, bool):
        return 'true' if value else 'false'
    if isinstance(value, (int, float)):
        return _format_fixed(_as_float64(value))
    return _to_json(value)


def _format_fixed(number: Any) -> str:
    """Formats a number as Go's ``strconv.FormatFloat(n, 'f', -1, 64)``
    does."""
    if isinstance(number, int):
        return str(number)
    if math.isnan(number):
        return 'NaN'
    if math.isinf(number):
        return '+Inf' if number > 0 else '-Inf'
    # repr gives the shortest digits that round-trip, as Go does. Formatting
    # the exact Decimal with 'f' ignores the context precision.
    text = format(decimal.Decimal(repr(number)), 'f')
    if '.' in text:
        text = text.rstrip('0').rstrip('.')
    return text


def _to_json(value: Any) -> str:
    """Returns the compact JSON text the backend gives a list or struct
    value."""
    if value is None:
        return 'null'
    if isinstance(value, str):
        return _json_string(value)
    if isinstance(value, bool):
        return 'true' if value else 'false'
    if isinstance(value, (int, float)):
        return _json_number(_as_float64(value))
    if isinstance(value, list):
        return '[' + ','.join(_to_json(item) for item in value) + ']'
    if isinstance(value, dict):
        # protojson writes struct fields in key order.
        return (
            '{'
            + ','.join(
                f'{_json_string(key)}:{_to_json(value[key])}'
                for key in sorted(value)
            )
            + '}'
        )
    raise ValueError(
        f'A value of type {type(value).__name__} is not a parameter value.'
    )


def _json_string(text: str) -> str:
    return _HTML_ESCAPE.sub(
        lambda match: _HTML_ESCAPES[match.group()],
        json.dumps(text, ensure_ascii=False),
    )


def _json_number(number: Any) -> str:
    """Formats a number as protojson does: fixed notation from 1e-6 up to
    1e21, and exponent notation otherwise."""
    if isinstance(number, int) or number == 0 or 1e-6 <= abs(number) < 1e21:
        return _format_fixed(number)
    return re.sub(r'e-0(\d)$', r'e-\1', repr(number))


def normalize_input_value(
    name: str,
    value: Any,
    parameter_spec: pipeline_spec_pb2.ComponentInputsSpec.ParameterSpec,
) -> Any:
    """Converts or checks a resolved value for the input it is passed to, as
    the backend's normalizeResolvedParameterValue does.

    A string input receives any other value as text. Other inputs must
    receive a value of their type. Inputs without a parameter type are
    left as they are.

    Raises:
        ValueError: If the value doesn't match the input's type.
    """
    parameter_type = parameter_spec.parameter_type
    if parameter_type == _ParameterType.PARAMETER_TYPE_ENUM_UNSPECIFIED:
        return value
    if parameter_type == _ParameterType.STRING:
        return to_text(value)
    if value is None:
        raise ValueError(f'Got null for input parameter {name}.')
    if isinstance(value, str):
        matches, actual = False, 'string'
    elif isinstance(value, bool):
        matches, actual = parameter_type == _ParameterType.BOOLEAN, 'bool'
    elif isinstance(value, (int, float)):
        matches = parameter_type in (
            _ParameterType.NUMBER_DOUBLE,
            _ParameterType.NUMBER_INTEGER,
        )
        actual = 'number'
    elif isinstance(value, list):
        matches, actual = parameter_type == _ParameterType.LIST, 'list'
    elif isinstance(value, dict):
        matches, actual = parameter_type in _STRUCT_TYPES, 'struct'
    else:
        raise ValueError(
            f'Input parameter {name} has a value of unknown type '
            f'{type(value).__name__}.'
        )
    if not matches:
        raise ValueError(
            f'Input parameter {name} type mismatch: expected '
            f'{_ParameterType.ParameterTypeEnum.Name(parameter_type)}, got '
            f'{actual}.'
        )
    return value
