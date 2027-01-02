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
"""CEL functions that compiled conditions call, with the semantics of cel-go,
which the backend evaluates conditions with."""

import math
import operator
import re
from typing import Any, Callable

_INT64_MIN = -(2**63)
_INT64_MAX = 2**63 - 1
# strconv.ParseInt(s, 10, 64) accepts an optional sign and ASCII digits.
_GO_INT = re.compile(r'[+-]?[0-9]+')
# strconv.ParseFloat accepts Go floating-point literals, in which single
# underscores may separate digits and a hexadecimal mantissa needs a binary
# exponent.
_DIGITS = '[0-9](?:_?[0-9])*'
_HEX_DIGITS = '[0-9a-fA-F](?:_?[0-9a-fA-F])*'
_GO_DECIMAL_FLOAT = re.compile(
    rf'[+-]?(?:{_DIGITS}(?:\.(?:{_DIGITS})?)?|\.{_DIGITS})'
    rf'(?:[eE][+-]?{_DIGITS})?'
)
_GO_HEX_FLOAT = re.compile(
    rf'[+-]?0[xX](?:_?{_HEX_DIGITS}(?:\.(?:{_HEX_DIGITS})?)?|\.{_HEX_DIGITS})'
    rf'[pP][+-]?{_DIGITS}'
)
_GO_SPECIAL_FLOATS = {
    'inf': math.inf,
    '+inf': math.inf,
    '-inf': -math.inf,
    'infinity': math.inf,
    '+infinity': math.inf,
    '-infinity': -math.inf,
    'nan': math.nan,
}
_CEL_TYPE_NAMES = {
    bool: 'bool',
    dict: 'map',
    float: 'double',
    int: 'int',
    list: 'list',
    str: 'string',
    type(None): 'null_type',
}


class CelError(ValueError):
    """An error that a CEL expression gives when it is evaluated.

    CEL's logical operators ignore it when their other operand decides
    the result.
    """


def int_literal(value: int) -> int:
    """Returns the value of an int literal, which CEL's parser limits to an
    int64.

    Raises:
        ValueError: If the literal doesn't fit an int64. The backend fails to
            compile such a condition, so this isn't a CelError.
    """
    if not _INT64_MIN <= value <= _INT64_MAX:
        raise ValueError('invalid int literal')
    return value


def to_int(value: Any) -> int:
    """Converts a value as CEL's int() does.

    Raises:
        CelError: If the value has no int() overload or doesn't fit an
            int64.
    """
    if isinstance(value, bool):
        raise CelError('no such overload: int(bool)')
    if isinstance(value, int):
        if not _INT64_MIN <= value <= _INT64_MAX:
            raise CelError('integer overflow')
        return value
    if isinstance(value, float):
        # cel-go's doubleToInt64Checked, which also rejects -2**63, NaN and
        # infinities.
        if not -(2.0**63) < value < 2.0**63:
            raise CelError('integer overflow')
        return int(value)
    if isinstance(value, str):
        if _GO_INT.fullmatch(value):
            number = int(value)
            if _INT64_MIN <= number <= _INT64_MAX:
                return number
        raise CelError("type conversion error from 'string' to 'int'")
    raise CelError(f'no such overload: int({_type_name(value)})')


def to_double(value: Any) -> float:
    """Converts a value as CEL's double() does.

    Raises:
        CelError: If the value has no double() overload or isn't a
            float64 number.
    """
    if isinstance(value, bool):
        raise CelError('no such overload: double(bool)')
    if isinstance(value, int):
        return float(to_int(value))
    if isinstance(value, float):
        return value
    if isinstance(value, str):
        return _parse_go_float(value)
    raise CelError(f'no such overload: double({_type_name(value)})')


def _parse_go_float(text: str) -> float:
    """Parses text as Go's strconv.ParseFloat(text, 64) does.

    Raises:
        CelError: If ParseFloat fails for the text.
    """
    error = CelError("type conversion error from 'string' to 'double'")
    if text.isascii() and text.lower() in _GO_SPECIAL_FLOATS:
        return _GO_SPECIAL_FLOATS[text.lower()]
    digits = text.replace('_', '')
    if _GO_DECIMAL_FLOAT.fullmatch(text):
        number = float(digits)
    elif _GO_HEX_FLOAT.fullmatch(text):
        try:
            number = float.fromhex(digits)
        except OverflowError:
            raise error from None
    else:
        raise error
    # ParseFloat fails for a number outside the float64 range.
    if math.isinf(number):
        raise error
    return number


def equals(left: Any, right: Any) -> bool:
    """Compares values with CEL's heterogeneous equality.

    Numbers are equal by value whatever their type, and lists and maps
    compare their elements that way. Values of other different types,
    such as a bool and a number, are unequal.
    """
    if _is_number(left) and _is_number(right):
        return _numbers_compare(operator.eq, left, right)
    if isinstance(left, list) and isinstance(right, list):
        return len(left) == len(right) and all(map(equals, left, right))
    if isinstance(left, dict) and isinstance(right, dict):
        return left.keys() == right.keys() and all(
            equals(value, right[key]) for key, value in left.items()
        )
    return type(left) is type(right) and left == right


def order(
    comparison: Callable[[Any, Any], bool], left: Any, right: Any
) -> bool:
    """Applies an ordering comparison, such as ``operator.lt``, as CEL does.

    Raises:
        CelError: If CEL can't order the values, such as a bool and a
            number, lists, or null.
    """
    if _is_number(left) and _is_number(right):
        return _numbers_compare(comparison, left, right)
    if type(left) is type(right) and isinstance(left, (bool, str)):
        return comparison(left, right)
    raise CelError(
        f'no such overload: {_type_name(left)} and {_type_name(right)} '
        "can't be ordered"
    )


def _numbers_compare(
    comparison: Callable[[Any, Any], bool], left: Any, right: Any
) -> bool:
    """Compares two numbers as cel-go does, which compares an int with a double
    as two doubles."""
    if isinstance(left, int) and isinstance(right, int):
        return comparison(left, right)
    return comparison(float(left), float(right))


def _is_number(value: Any) -> bool:
    """Returns whether a value is a CEL int or double, which a bool isn't."""
    return isinstance(value, (int, float)) and not isinstance(value, bool)


def _type_name(value: Any) -> str:
    """Returns the CEL name of a value's type."""
    return _CEL_TYPE_NAMES.get(type(value), type(value).__name__)
