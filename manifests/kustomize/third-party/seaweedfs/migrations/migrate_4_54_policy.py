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

"""Convert an exported KFP 4.54 mlpipeline bucket policy to 4.55."""

import json
import sys
from pathlib import Path


def migrate_policy(policy):
    legacy = json.loads(
        Path(__file__).with_name('4.54-bucket-policy.json').read_text()
    )
    if (
        not isinstance(policy, dict)
        or policy.get('Version') != legacy['Version']
    ):
        raise ValueError('Expected a KFP bucket policy with Version 2012-10-17')
    statements = policy.get('Statement')
    if not isinstance(statements, list) or not all(
        isinstance(rule, dict) for rule in statements
    ):
        raise ValueError('Expected a list of bucket policy statements')

    old_root = next(
        rule
        for rule in legacy['Statement']
        if rule['Sid'] == 'AllowTopLevelDelimitedBrowse'
    )
    new_root = {
        **old_root,
        'Sid': 'AllowEmptyPrefixDelimitedBrowse',
        'Condition': {'StringEquals': {'s3:prefix': '', 's3:delimiter': '/'}},
    }
    managed_ids = {rule['Sid'] for rule in legacy['Statement']} | {
        new_root['Sid']
    }
    managed = [rule for rule in statements if rule.get('Sid') in managed_ids]
    for root in (old_root, new_root):
        expected = [
            root if rule == old_root else rule for rule in legacy['Statement']
        ]
        if len(managed) == len(expected) and all(
            rule in managed for rule in expected
        ):
            return {
                **policy,
                'Statement': [
                    new_root if rule == old_root else rule
                    for rule in statements
                ],
            }
    raise ValueError(
        'Managed statements are missing, customized, or duplicated; review the policy manually'
    )


if __name__ == '__main__':
    try:
        migrated = migrate_policy(json.load(sys.stdin))
    except ValueError as error:
        sys.exit(str(error))
    print(json.dumps(migrated, indent=2))
