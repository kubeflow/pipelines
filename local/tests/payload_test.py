# Copyright 2026 The Kubeflow Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import json
import pathlib

import pytest
from kfp_standalone import instance
from kfp_standalone import payload as payload_lib


def test_locates_the_payload_named_by_the_environment(
    monkeypatch: pytest.MonkeyPatch, fake_payload: pathlib.Path
) -> None:
    monkeypatch.setenv(payload_lib.PAYLOAD_ENV, str(fake_payload))
    payload = payload_lib.locate()
    assert payload.api_server == fake_payload / 'bin' / 'apiserver'
    assert payload.api_config == fake_payload / 'config'
    assert payload.ui_server == (
        fake_payload / 'ui' / 'server' / 'dist' / 'server.js'
    )
    assert payload.ui_static == fake_payload / 'ui' / 'client'


def test_an_installation_from_source_says_how_to_build(
    monkeypatch: pytest.MonkeyPatch, tmp_path: pathlib.Path
) -> None:
    monkeypatch.delenv(payload_lib.PAYLOAD_ENV, raising=False)
    monkeypatch.setattr(payload_lib, '_PACKAGED', tmp_path / 'absent')
    with pytest.raises(instance.InstanceError, match='contains no server'):
        payload_lib.locate()


def test_a_directory_that_is_not_a_payload_is_rejected(
    monkeypatch: pytest.MonkeyPatch, tmp_path: pathlib.Path
) -> None:
    monkeypatch.setenv(payload_lib.PAYLOAD_ENV, str(tmp_path))
    with pytest.raises(
        instance.InstanceError, match='is not a kfp-standalone payload'
    ):
        payload_lib.locate()


def test_a_payload_for_another_platform_is_rejected(
    monkeypatch: pytest.MonkeyPatch, fake_payload: pathlib.Path
) -> None:
    (fake_payload / 'manifest.json').write_text(
        json.dumps({'platform': 'plan9-mips'})
    )
    monkeypatch.setenv(payload_lib.PAYLOAD_ENV, str(fake_payload))
    with pytest.raises(instance.InstanceError, match='built for plan9-mips'):
        payload_lib.locate()


def test_a_server_that_cannot_be_executed_is_rejected(
    monkeypatch: pytest.MonkeyPatch, fake_payload: pathlib.Path
) -> None:
    (fake_payload / 'bin' / 'apiserver').chmod(0o644)
    monkeypatch.setenv(payload_lib.PAYLOAD_ENV, str(fake_payload))
    with pytest.raises(instance.InstanceError, match='not executable'):
        payload_lib.locate()


# An interrupted build or installation leaves a payload with a directory
# where the server belongs. A directory can be "executed", which is how it
# is searched, so it passed the check and the start ended in a traceback.
def test_a_directory_in_place_of_the_server_is_rejected(
    monkeypatch: pytest.MonkeyPatch, fake_payload: pathlib.Path
) -> None:
    (fake_payload / 'bin' / 'apiserver').unlink()
    (fake_payload / 'bin' / 'apiserver').mkdir()
    monkeypatch.setenv(payload_lib.PAYLOAD_ENV, str(fake_payload))
    with pytest.raises(instance.InstanceError, match='not executable'):
        payload_lib.locate()


@pytest.mark.parametrize(
    'content, problem',
    [
        ('{"platform": ', 'cannot be read'),
        ('["linux-x86_64"]', 'is not a JSON object'),
    ],
)
def test_a_manifest_that_cannot_be_used_is_reported_with_what_to_do(
    monkeypatch: pytest.MonkeyPatch,
    fake_payload: pathlib.Path,
    content: str,
    problem: str,
) -> None:
    manifest = fake_payload / 'manifest.json'
    manifest.write_text(content)
    monkeypatch.setenv(payload_lib.PAYLOAD_ENV, str(fake_payload))
    with pytest.raises(instance.InstanceError) as error:
        payload_lib.locate()
    assert f'The payload manifest {manifest} {problem}' in str(error.value)
    assert 'reinstall kfp-standalone' in str(error.value)


def _payload(fake_payload: pathlib.Path) -> payload_lib.Payload:
    return payload_lib.Payload(
        root=fake_payload,
        manifest=json.loads((fake_payload / 'manifest.json').read_text()),
    )


def test_finds_a_recent_enough_node(
    monkeypatch: pytest.MonkeyPatch,
    fake_payload: pathlib.Path,
    fake_tools: pathlib.Path,
) -> None:
    monkeypatch.setenv('PATH', str(fake_tools))
    assert payload_lib.find_node(_payload(fake_payload)) == str(
        fake_tools / 'node'
    )


def test_an_older_node_is_rejected_with_the_alternative(
    monkeypatch: pytest.MonkeyPatch,
    fake_payload: pathlib.Path,
    fake_tools: pathlib.Path,
) -> None:
    monkeypatch.setenv('PATH', str(fake_tools))
    monkeypatch.setenv('FAKE_NODE_VERSION', 'v18.20.4')
    with pytest.raises(instance.InstanceError) as error:
        payload_lib.find_node(_payload(fake_payload))
    assert 'Node.js 24 or newer' in str(error.value)
    assert 'v18.20.4' in str(error.value)
    assert 'kfp local server' in str(error.value)


def test_a_missing_node_is_reported_with_the_alternative(
    monkeypatch: pytest.MonkeyPatch,
    fake_payload: pathlib.Path,
    tmp_path: pathlib.Path,
) -> None:
    monkeypatch.setenv('PATH', str(tmp_path))
    with pytest.raises(instance.InstanceError) as error:
        payload_lib.find_node(_payload(fake_payload))
    assert 'not found on PATH' in str(error.value)
    assert 'kfp local server' in str(error.value)
