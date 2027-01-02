# Copyright 2021 The Kubeflow Authors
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
"""Definitions of utils methods."""

import importlib
import os
import re
import sys
import types
from typing import List, Optional

COMPONENT_NAME_PREFIX = 'comp-'
_EXECUTOR_LABEL_PREFIX = 'exec-'


class _ModuleDirectory(str):
    """Give each load a distinct path entry even for identical directories."""


def load_module(module_name: str, module_directory: str) -> types.ModuleType:
    """Dynamically imports the Python module with the given name and package
    path.

    E.g., Assuming there is a file called `my_module.py` under
    `/some/directory/my_module`, we can use::

        load_module('my_module', '/some/directory')

    to effectively `import mymodule`.

    Args:
        module_name: The name of the module.
        package_path: The package under which the specified module resides.
    """
    module_spec = importlib.util.spec_from_file_location(
        name=module_name,
        location=os.path.join(module_directory, f'{module_name}.py'),
    )
    module = importlib.util.module_from_spec(module_spec)
    directory = _ModuleDirectory(module_directory)
    search_path = sys.path
    missing = object()
    previous = sys.modules.get(module_name, missing)
    sys.modules[module_name] = module
    search_path.insert(0, directory)
    try:
        module_spec.loader.exec_module(module)
    except BaseException:
        if sys.modules.get(module_name) is module:
            if previous is missing:
                sys.modules.pop(module_name, None)
            else:
                sys.modules[module_name] = previous
        # Module code may have reordered or rebound sys.path.
        paths = [search_path]
        if sys.path is not search_path and isinstance(sys.path, list):
            paths.append(sys.path)
        for path in paths:
            for index, entry in enumerate(path):
                if entry is directory:
                    del path[index]
                    break
        raise
    return module


def maybe_rename_for_k8s(name: str) -> str:
    """Cleans and converts a name to be k8s compatible.

    Args:
      name: The original name.

    Returns:
      A sanitized name.
    """
    return (
        re.sub('-+', '-', re.sub('[^-0-9a-z]+', '-', name.lower()))
        .lstrip('-')
        .rstrip('-')
    )


def sanitize_input_name(name: str) -> str:
    """Sanitizes input name."""
    return re.sub('[^_0-9a-z]+', '_', name.lower()).lstrip('_').rstrip('_')


def sanitize_component_name(name: str) -> str:
    """Sanitizes component name."""
    return COMPONENT_NAME_PREFIX + maybe_rename_for_k8s(name)


def sanitize_task_name(name: str) -> str:
    """Sanitizes task name."""
    return maybe_rename_for_k8s(name)


def sanitize_executor_label(label: str) -> str:
    """Sanitizes executor label."""
    return _EXECUTOR_LABEL_PREFIX + maybe_rename_for_k8s(label)


def make_name_unique_by_adding_index(
    name: str,
    collection: List[str],
    delimiter: str,
) -> str:
    """Makes a unique name by adding index.

    The index starts from 2 and increase by 1 until we find a unique name.

    Args:
        name: The original name.
        collection: The collection of existing names.
        delimiter: The delimiter to connect the original name and an index.

    Returns:
        A unique name composed of name+delimiter+next index
    """
    unique_name = name
    if unique_name in collection:
        for i in range(2, sys.maxsize**10):
            unique_name = name + delimiter + str(i)
            if unique_name not in collection:
                break
    return unique_name


def validate_pipeline_name(name: str) -> None:
    """Validate pipeline name.

    A valid pipeline name should match ^[a-z0-9][a-z0-9-]{0,127}$.

    Args:
        name: The pipeline name.

    Raises:
        ValueError if the pipeline name doesn't conform to the regular expression.
    """
    pattern = re.compile(r'^[a-z0-9][a-z0-9-]{0,127}$')
    if not pattern.fullmatch(name):
        raise ValueError(
            'Invalid pipeline name: %s.\n'
            'Please specify a pipeline name that matches the regular '
            'expression "^[a-z0-9][a-z0-9-]{0,127}$" using '
            '`dsl.pipeline(name=...)` decorator.' % name
        )


# Kubernetes resource quantity grammar, without the leading sign and without
# the suffix-only form that Kubernetes reads as zero:
# https://kubernetes.io/docs/reference/kubernetes-api/common-definitions/quantity/
_RESOURCE_QUANTITY_PATTERN = re.compile(
    r'^\+?(?:[0-9]+\.[0-9]*|\.[0-9]+|[0-9]+)'
    r'(?:Ki|Mi|Gi|Ti|Pi|Ei|[numkMGTPE]|[eE][+-]?[0-9]+)?$'
)


def normalize_resource_quantity(value: str) -> Optional[str]:
    """Normalizes a Kubernetes resource quantity such as ``'1.5Gi'``.

    KFP accepts ``'K'`` as a kilobyte suffix, but Kubernetes
    only reads the lowercase ``'k'`` and rejects the rest of the quantity when
    it sees ``'K'``. Such a value is rewritten rather than refused, so pipelines
    written against the older docs keep compiling and start reaching the cluster
    intact.

    Args:
        value: The quantity to normalize.

    Returns:
        The quantity Kubernetes will accept, or None when value is not a
        non-negative quantity.
    """
    if not isinstance(value, str):
        return None
    if value.endswith('K'):
        value = value[:-1] + 'k'
    return value if _RESOURCE_QUANTITY_PATTERN.match(value) else None
