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
"""Read supported pip configuration options in a separate process."""

import json

from pip._internal.configuration import Configuration
from pip._internal.exceptions import ConfigurationError

_PIP_CONFIG_OPTIONS = {
    'index-url',
    'extra-index-url',
    'trusted-host',
    'timeout',
    'retries',
    'no-cache-dir',
    'disable-pip-version-check',
}


def main() -> None:
    config = Configuration(isolated=False)
    config.load()
    options = {}
    # An empty setting does not override a nonempty setting in another
    # section. Environment variables are in pip's separate :env: section.
    for section in ('global', 'install'):
        for option in _PIP_CONFIG_OPTIONS:
            try:
                value = config.get_value(f'{section}.{option}')
            except ConfigurationError:
                continue
            if value:
                options[option] = value
    print(json.dumps(options))


if __name__ == '__main__':
    main()
