"""Deployment inventory coverage and evidence regressions."""

import json
import subprocess
import tempfile
import unittest
from collections.abc import Callable
from pathlib import Path
from typing import Any
from unittest import mock

import yaml

from . import deployed_images as inventory


def istio_documents(values: dict[str, Any]) -> list[dict[str, Any]]:
    version = values['global']['tag']
    return [
        {
            'kind': 'Pod',
            'spec': {
                'containers': [
                    {'image': name + ':' + version}
                    for name in sorted(inventory.ISTIO_REPOSITORIES)
                ]
            },
        },
        {
            'kind': 'ConfigMap',
            'metadata': {'name': 'istio-sidecar-injector'},
            'data': {'values': json.dumps(values)},
        },
        {
            'kind': 'ConfigMap',
            'metadata': {'name': 'istio-cni-config'},
            'data': {'CURRENT_AGENT_VERSION': version},
        },
    ]


def write_inventory_fixture(directory, image='example.org/controller:v1'):
    directory = Path(directory)
    directory.mkdir(parents=True, exist_ok=True)
    profiles = [
        'manifests/kustomize/env/platform-agnostic',
        'manifests/kustomize/env/platform-agnostic-multi-user',
    ]
    sources = {
        inventory.SOURCE_PATHS[1]: 'KUBEFLOW_MANIFESTS_SHA="'
        + 'a' * 40
        + '"\n',
        inventory.SOURCE_PATHS[2]: 'CERT_MANAGER_VERSION ?= v1.16.2\n',
        inventory.SOURCE_PATHS[3]: json.dumps({'CACHE_IMAGE': image}),
        inventory.SOURCE_PATHS[4]: 'const defaultTensorflowImage = "'
        + image
        + '"',
        inventory.SOURCE_PATHS[5]: "const DEFAULT_TF_IMAGE = '" + image + "';",
        inventory.CACHE_CONSUMER: 'os.LookupEnv("CACHE_IMAGE")',
    }
    sources[inventory.SOURCE_PATHS[1]] += '\n'.join(
        'kubectl apply -k "https://github.com/kubeflow/community-distribution/'
        + path
        + '?ref=${KUBEFLOW_MANIFESTS_SHA}"'
        for path in inventory.PREREQUISITES.values()
    )
    sources[inventory.SOURCE_PATHS[2]] += (
        'kubectl apply -f https://github.com/cert-manager/'
        'cert-manager/releases/download/$(CERT_MANAGER_VERSION)/cert-manager.yaml\n'
    )
    _, prerequisites = inventory._pins(sources)
    inputs = {
        'profiles': profiles,
        'sources': sources,
        'kustomizations': {
            profile + '/kustomization.yaml': 'resources: []'
            for profile in profiles
        },
        'dependencies': {},
        'aliases': {},
        'prerequisites': prerequisites,
    }
    rendered = 'spec:\n  containers:\n  - image: ' + image + '\n'
    renders = {profile: rendered for profile in profiles}
    renders.update(
        {'prerequisite/' + name: rendered for name in inputs['prerequisites']}
    )
    (directory / 'inputs.json').write_text(json.dumps(inputs))
    (directory / 'rendered.json').write_text(json.dumps(renders))
    return inventory.discover(directory)


def use_sourced_helper(sources, *statements):
    sources[inventory.DEPLOY_INSTALLER] = (
        'source "${C_DIR}/ci-istio.sh"\n'
        '  apply_ci_istio\n'
        '  kubectl apply -k "https://github.com/kubeflow/community-distribution/'
        + inventory.PREREQUISITES['profiles']
        + '?ref=${KUBEFLOW_MANIFESTS_SHA}"\n'
    )
    sources[inventory.CI_ISTIO_INSTALLER] = (
        'KUBEFLOW_MANIFESTS_SHA="'
        + 'a' * 40
        + '"\napply_ci_istio() {\n'
        + ''.join(
            '  ' + line + '\n'
            for line in (inventory.CI_ISTIO_BASE, *statements)
        )
        + '}\n'
    )


Renderer = Callable[..., str]


def write_source(source: Path, files: dict[str, str]) -> None:
    for relative, content in files.items():
        path = source / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content)


def capture_fixture(
    source: Path, output: Path
) -> tuple[dict[str, Any], list[str]]:
    """Capture a fixture source; return the result and the built paths."""
    with (
        mock.patch.object(
            inventory.subprocess, 'check_output', return_value='kind: Pod'
        ) as render,
        mock.patch.object(inventory.urllib.request, 'urlopen') as urlopen,
    ):
        urlopen.return_value.__enter__.return_value.read.return_value = (
            b'kind: Pod'
        )
        result = inventory.capture(source, '/unused/kustomize', output)
    return result, [call.args[0][-1] for call in render.call_args_list]


def checkout_renderer(root: Path) -> Renderer:
    """Render this checkout's profiles without running kustomize."""

    def render(command: list[str], *, text: bool, timeout: int) -> str:
        if command[-1] == str(root / inventory.ISTIO_OVERLAY):
            values = json.loads((root / inventory.ISTIO_INPUTS[1]).read_text())
            return yaml.safe_dump_all(istio_documents(values))
        return 'spec:\n  containers:\n  - image: example.org/app:v1\n'

    return render


def capture_checkout(
    root: Path, output: Path, render: Renderer
) -> dict[str, Any]:
    with (
        mock.patch.object(
            inventory.subprocess, 'check_output', side_effect=render
        ),
        mock.patch.object(inventory.urllib.request, 'urlopen') as urlopen,
    ):
        urlopen.return_value.__enter__.return_value.read.return_value = (
            b'kind: Certificate\n'
        )
        return inventory.capture(root, '/tools/kustomize', output)


CI_ISTIO_COMMANDS = [
    inventory.CI_ISTIO_APPLY.format(target)
    for target in ('istio-crds', 'istio-namespace', 'istio-install')
]


class InventoryTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.path = Path(self.temp.name)
        write_inventory_fixture(self.path)

    def edit(self, name, fn):
        path = self.path / name
        data = json.loads(path.read_text())
        fn(data)
        path.write_text(json.dumps(data))

    def test_missing_runtime_source_fails_closed(self):
        self.edit(
            'inputs.json',
            lambda data: data['sources'].pop(inventory.SOURCE_PATHS[4]),
        )
        with self.assertRaisesRegex(
            ValueError, 'Missing or unexpected inventory source'
        ):
            inventory.discover(self.path)

    def test_capture_missing_source_fails_before_rendering(self):
        with self.assertRaisesRegex(ValueError, 'Missing inventory source'):
            inventory.capture(
                self.path / 'absent-source',
                '/unused/kustomize',
                self.path / 'output',
            )

    def test_capture_sourced_istio_installer_preserves_both_prerequisite_pins(
        self,
    ):
        inputs = json.loads((self.path / 'inputs.json').read_text())
        source = self.path / 'source'
        installer = '.github/resources/scripts/deploy-kfp.sh'
        helper = '.github/resources/scripts/ci-istio.sh'
        sha = '2b97be072f7d8889a2404c00fcaac2027bdac17c'
        distribution = 'https://github.com/kubeflow/community-distribution'
        profiles = 'applications/dashboard/upstream/profile-controller/overlays/kubeflow'
        inputs['sources'][installer] = (
            'source "${C_DIR}/ci-istio.sh"\n'
            '  apply_ci_istio\n'
            f'  kubectl apply -k "{distribution}/{profiles}'
            '?ref=${KUBEFLOW_MANIFESTS_SHA}"\n'
        )
        helper_content = (
            f'KUBEFLOW_MANIFESTS_SHA="{sha}"\n'
            'apply_ci_istio() {\n'
            f'  local base={distribution}/common/istio\n'
            '  kubectl apply -k "$base/istio-install/base?ref=$KUBEFLOW_MANIFESTS_SHA"\n'
            '}\n'
        )
        inputs['sources'][helper] = helper_content
        for relative, content in {
            **inputs['sources'],
            **inputs['kustomizations'],
        }.items():
            path = source / relative
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(content)
        output = self.path / 'captured'
        istio = f'{distribution}/common/istio/istio-install/base?ref={sha}'
        rendered = (
            'spec:\n  containers:\n  - image: docker.io/istio/pilot:1.31.4\n'
        )
        with (
            mock.patch.object(
                inventory.subprocess, 'check_output', return_value=rendered
            ) as render,
            mock.patch.object(inventory.urllib.request, 'urlopen') as urlopen,
        ):
            urlopen.return_value.__enter__.return_value.read.return_value = (
                b'kind: Certificate\n'
            )
            result = inventory.capture(source, '/tools/kustomize', output)
        self.assertIn(
            mock.call(
                ['/tools/kustomize', 'build', istio], text=True, timeout=300
            ),
            render.call_args_list,
        )
        captured = json.loads((output / 'inputs.json').read_text())
        self.assertEqual(captured['sources'][helper], helper_content)
        self.assertEqual(captured['prerequisites']['istio'], istio)
        self.assertEqual(
            captured['prerequisites']['profiles'],
            f'{distribution}/{profiles}?ref={sha}',
        )
        self.assertEqual(
            result['profiles']['prerequisite/istio'],
            ['docker.io/istio/pilot:1.31.4'],
        )
        for updates, error in (
            ({}, 'Missing or unexpected inventory source'),
            (
                {
                    helper: helper_content.replace(
                        'istio-install/base', 'another-install/base'
                    )
                },
                'installer location changed',
            ),
            (
                {
                    helper: helper_content.replace(
                        '}\n',
                        '  kubectl apply -k "$base/another-install/base'
                        '?ref=$KUBEFLOW_MANIFESTS_SHA"\n}\n',
                    )
                },
                'installer location changed',
            ),
            (
                {
                    installer: f'KUBEFLOW_MANIFESTS_SHA="{sha}"\n'
                    + captured['sources'][installer],
                    helper: helper_content,
                },
                'Cannot identify prerequisite commit',
            ),
        ):
            with self.subTest(error=error):
                sources = {
                    key: value
                    for key, value in captured['sources'].items()
                    if key != helper
                }
                sources.update(updates)
                (output / 'inputs.json').write_text(
                    json.dumps({**captured, 'sources': sources})
                )
                with self.assertRaisesRegex(ValueError, error):
                    inventory.discover(output)

    def test_sourced_helper_accepts_only_known_statements(self):
        sources = json.loads((self.path / 'inputs.json').read_text())['sources']
        use_sourced_helper(sources, *CI_ISTIO_COMMANDS)
        _, pins = inventory._pins(sources)
        self.assertTrue(
            pins['istio'].endswith('/istio-install/base?ref=' + 'a' * 40)
        )
        setup, install = CI_ISTIO_COMMANDS[:2], CI_ISTIO_COMMANDS[2]
        for statements in (
            [*setup, 'base="$base/overlays/hardened"', install],
            [*setup, inventory.CI_ISTIO_BASE + '/overlays/hardened', install],
            [*CI_ISTIO_COMMANDS, 'helm install extra example/chart'],
        ):
            with self.subTest(statements=statements[2:]):
                use_sourced_helper(sources, *statements)
                with self.assertRaisesRegex(
                    ValueError, 'installer location changed'
                ):
                    inventory._pins(sources)

    def test_commented_prerequisite_command_is_not_an_install(self):
        def comment_out(data):
            sources = data['sources']
            sources[inventory.DEPLOY_INSTALLER] = sources[
                inventory.DEPLOY_INSTALLER
            ].replace('kubectl apply -k', '# kubectl apply -k')

        self.edit('inputs.json', comment_out)
        with self.assertRaisesRegex(ValueError, 'installer location changed'):
            inventory.discover(self.path)

    def test_prerequisite_url_must_be_the_applied_target(self):
        original = (self.path / 'inputs.json').read_text()
        expected = (
            'https://github.com/kubeflow/community-distribution/'
            + inventory.PREREQUISITES['profiles']
            + '?ref=${KUBEFLOW_MANIFESTS_SHA}'
        )
        changed = expected.replace('overlays/kubeflow', 'overlays/standalone')
        for name, command in (
            ('comment', f'kubectl apply -k "{changed}" # {expected}'),
            (
                'second target',
                f'kubectl apply -k "{expected}"\nkubectl apply -k "{changed}"',
            ),
        ):
            with self.subTest(name):
                (self.path / 'inputs.json').write_text(original)
                self.edit(
                    'inputs.json',
                    lambda data: data['sources'].update(
                        {
                            inventory.DEPLOY_INSTALLER: data['sources'][
                                inventory.DEPLOY_INSTALLER
                            ].replace(f'kubectl apply -k "{expected}"', command)
                        }
                    ),
                )
                with self.assertRaisesRegex(
                    ValueError, 'installer location changed'
                ):
                    inventory.discover(self.path)

    def test_checked_in_installers_resolve_prerequisite_pins(self):
        # The scheduled inventory parses these scripts from each branch head.
        root = Path(__file__).resolve().parents[2]
        output = self.path / 'checkout'
        capture_checkout(root, output, checkout_renderer(root))
        captured = json.loads((output / 'inputs.json').read_text())
        sha, prerequisites = inventory._pins(captured['sources'])
        self.assertEqual(captured['prerequisites'], prerequisites)
        self.assertEqual(
            set(prerequisites), {*inventory.PREREQUISITES, 'cert-manager'}
        )
        self.assertEqual(prerequisites['istio'], inventory.ISTIO_OVERLAY)
        self.assertTrue(prerequisites['profiles'].endswith('?ref=' + sha))

    def test_checked_in_components_render_through_their_overlays(self) -> None:
        # kustomize 5.8.1 cannot build these alone: both patch the
        # pipeline-install-config ConfigMap that only their overlays provide.
        env = 'manifests/kustomize/env/cert-manager/'
        components = {
            env + 'platform-agnostic-standalone-tls/patches',
            env + 'postgresql-tls',
        }
        overlays = {
            env + 'platform-agnostic-standalone-tls',
            env + 'platform-agnostic-standalone-tls-postgresql',
        }
        root = Path(__file__).resolve().parents[2]
        render_checkout = checkout_renderer(root)

        def render(command: list[str], *, text: bool, timeout: int) -> str:
            if command[-1] in {str(root / path) for path in components}:
                raise subprocess.CalledProcessError(
                    1,
                    command,
                    stderr='Error: nothing selected by ConfigMap.[noVer]'
                    '.[noGrp]/pipeline-install-config.[noNs]'
                    ':metadata.namespace',
                )
            return render_checkout(command, text=text, timeout=timeout)

        output = self.path / 'checkout'
        result = capture_checkout(root, output, render)
        self.assertLessEqual(overlays, set(result['profiles']))
        self.assertFalse(components & set(result['profiles']))
        captured = json.loads((output / 'inputs.json').read_text())
        self.assertLessEqual(
            {path + '/kustomization.yaml' for path in components},
            set(captured['kustomizations']),
        )

    def test_components_render_only_through_including_profiles(self) -> None:
        profile = 'manifests/kustomize/env/platform-agnostic'
        shared = 'manifests/kustomize/env/shared'
        nested = 'manifests/kustomize/env/shared/nested'
        original = json.loads((self.path / 'inputs.json').read_text())

        def write(
            includes: str, profiles: list[str] = original['profiles']
        ) -> None:
            inputs = json.loads(json.dumps(original))
            inputs['profiles'] = profiles
            inputs['kustomizations'].update(
                {
                    profile + '/kustomization.yaml': 'resources: []\n'
                    + includes,
                    shared + '/kustomization.yaml': (
                        'Kind: Component\ncomponents:\n- nested/\n'
                    ),
                    nested + '/kustomization.yaml': 'kind: Component\n',
                }
            )
            (self.path / 'inputs.json').write_text(json.dumps(inputs))

        # kustomize matches field names in any case and expands merge keys.
        for includes in (
            'components:\n- ../shared\n',
            'Components:\n- ../shared\n',
            '<<: {components: [../shared]}\n',
        ):
            with self.subTest(includes=includes):
                write(includes)
                rendered = inventory.discover(self.path)['profiles']
                self.assertFalse({shared, nested} & set(rendered))
        # kustomize keeps one of two spellings of a field by an ordering
        # the inventory does not reproduce.
        for includes in (
            'components: []\nComponents:\n- ../shared\n',
            '<<: {components: [../shared]}\nComponents: []\n',
        ):
            with self.subTest(includes=includes):
                write(includes)
                with self.assertRaisesRegex(
                    ValueError,
                    'Ambiguous kustomization field components in ' + profile,
                ):
                    inventory.discover(self.path)
        write('')
        with self.assertRaisesRegex(
            ValueError,
            'Component not included by any inventoried profile: '
            + shared
            + ', '
            + nested,
        ):
            inventory.discover(self.path)
        write(
            'components:\n- ../shared\n',
            sorted([*original['profiles'], shared]),
        )
        self.edit(
            'rendered.json', lambda data: data.update({shared: 'kind: Pod'})
        )
        with self.assertRaisesRegex(ValueError, 'catalog differs'):
            inventory.discover(self.path)

    def test_kustomization_values_are_read_as_kustomize_reads_them(
        self,
    ) -> None:
        # release-2.18's legacy metadata overlay splits an argument on `=`,
        # which a YAML 1.1 loader cannot construct.
        profile = inventory.LEGACY + 'db'
        self.edit(
            'inputs.json',
            lambda data: (
                data['profiles'].insert(0, profile),
                data['kustomizations'].update(
                    {
                        profile + '/kustomization.yaml': (
                            'replacements:\n- targets:\n  - options:\n'
                            '      delimiter: =\n'
                        )
                    }
                ),
            ),
        )
        self.edit(
            'rendered.json',
            lambda data: data.update({profile: 'kind: Deployment'}),
        )
        self.assertIn(profile, inventory.discover(self.path)['profiles'])

    def test_date_shaped_reference_is_a_path(self) -> None:
        # YAML 1.1 reads a bare 2026-12-16 as a date; kustomize loads it as
        # a directory.
        profile = 'manifests/kustomize/env/platform-agnostic'
        component = profile + '/2026-12-16'
        self.edit(
            'inputs.json',
            lambda data: data['kustomizations'].update(
                {
                    profile + '/kustomization.yaml': (
                        'resources: []\ncomponents:\n- 2026-12-16\n'
                    ),
                    component + '/kustomization.yaml': 'kind: Component\n',
                }
            ),
        )
        self.assertNotIn(component, inventory.discover(self.path)['profiles'])

    def test_kustomization_outside_the_checkout_is_not_read(self) -> None:
        inputs = json.loads((self.path / 'inputs.json').read_text())
        outside = self.path / 'outside.yaml'
        outside.write_text('resources: []\ntoken: not-for-evidence\n')
        profile = 'manifests/kustomize/env/platform-agnostic/kustomization.yaml'
        base = 'manifests/kustomize/base/kustomization.yaml'
        for link, loader in (
            (profile, None),
            (base, 'resources:\n- ../../base\n'),
        ):
            with self.subTest(link=link):
                source = self.path / 'source' / Path(link).parent.name
                files = {**inputs['sources'], **inputs['kustomizations']}
                if loader:
                    files[profile] = loader
                files.pop(link, None)
                write_source(source, files)
                (source / link).parent.mkdir(parents=True, exist_ok=True)
                (source / link).symlink_to(outside)
                output = self.path / 'captured' / Path(link).parent.name
                with self.assertRaisesRegex(
                    ValueError, link + ' resolves outside the source checkout'
                ):
                    capture_fixture(source, output)
                self.assertFalse((output / 'inputs.json').exists())

    def test_unincluded_component_fails_after_saving_inputs(self) -> None:
        inputs = json.loads((self.path / 'inputs.json').read_text())
        source = self.path / 'source'
        write_source(
            source,
            {
                **inputs['sources'],
                **inputs['kustomizations'],
                'manifests/kustomize/env/shared/kustomization.yaml': (
                    'kind: Component\n'
                ),
            },
        )
        output = self.path / 'captured'
        with (
            mock.patch.object(inventory.subprocess, 'check_output') as render,
            mock.patch.object(inventory.urllib.request, 'urlopen') as urlopen,
        ):
            with self.assertRaisesRegex(ValueError, 'Component not included'):
                inventory.capture(source, '/unused/kustomize', output)
        render.assert_not_called()
        urlopen.assert_not_called()
        self.assertEqual(json.loads((output / 'rendered.json').read_text()), {})
        with self.assertRaisesRegex(ValueError, 'Component not included'):
            inventory.discover(output)

    def test_component_loaded_from_outside_the_catalog(self) -> None:
        inputs = json.loads((self.path / 'inputs.json').read_text())
        profile = 'manifests/kustomize/env/platform-agnostic/kustomization.yaml'
        component = 'manifests/kustomize/env/shared'
        # A base, or a Component outside the catalog, can load an
        # inventoried Component.
        for outside, loader, text in (
            (
                'manifests/kustomize/base/installs/generic',
                'resources:\n- ../../base/installs/generic\n'
                '- deployment.yaml\n- https://github.com/example/remote\n',
                'components:\n- ../../../env/shared\n',
            ),
            (
                'manifests/kustomize/components/outer',
                'components:\n- ../../components/outer\n',
                'kind: Component\ncomponents:\n- ../../env/shared\n',
            ),
        ):
            with self.subTest(outside=outside):
                name = Path(outside).name
                source = self.path / 'source' / name
                dependency = outside + '/kustomization.yaml'
                files = {
                    **inputs['sources'],
                    **inputs['kustomizations'],
                    profile: loader,
                    dependency: text,
                    component + '/kustomization.yaml': 'kind: Component\n',
                }
                write_source(source, files)
                output = self.path / 'captured' / name
                result, built = capture_fixture(source, output)
                self.assertNotIn(component, result['profiles'])
                self.assertNotIn(str(source / component), built)
                captured = json.loads((output / 'inputs.json').read_text())
                self.assertEqual(
                    captured['dependencies'], {dependency: files[dependency]}
                )
                # Discovery follows it from the saved inputs alone.
                captured['dependencies'] = {}
                (output / 'inputs.json').write_text(json.dumps(captured))
                with self.assertRaisesRegex(
                    ValueError, 'Component not included'
                ):
                    inventory.discover(output)

    def test_component_loaded_through_a_symlinked_directory(self) -> None:
        inputs = json.loads((self.path / 'inputs.json').read_text())
        source = self.path / 'source'
        profile = 'manifests/kustomize/env/platform-agnostic/kustomization.yaml'
        link = 'manifests/kustomize/base/link'
        component = 'manifests/kustomize/env/shared'
        write_source(
            source,
            {
                **inputs['sources'],
                **inputs['kustomizations'],
                profile: 'components:\n- ../../base/link\n',
                component + '/kustomization.yaml': 'kind: Component\n',
            },
        )
        (source / link).parent.mkdir(parents=True)
        (source / link).symlink_to('../env/shared')
        output = self.path / 'captured'
        result, built = capture_fixture(source, output)
        self.assertNotIn(component, result['profiles'])
        self.assertNotIn(str(source / component), built)
        captured = json.loads((output / 'inputs.json').read_text())
        self.assertEqual(captured['aliases'], {link: component})
        self.assertEqual(captured['dependencies'], {})
        # Discovery resolves the symlink from the saved inputs alone.
        captured['aliases'] = {}
        (output / 'inputs.json').write_text(json.dumps(captured))
        with self.assertRaisesRegex(ValueError, 'Component not included'):
            inventory.discover(output)

    def test_failed_render_preserves_partial_evidence_but_cannot_qualify(self):
        inputs = json.loads((self.path / 'inputs.json').read_text())
        source = self.path / 'source'
        for relative, content in {
            **inputs['sources'],
            **inputs['kustomizations'],
        }.items():
            path = source / relative
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(content)
        output = self.path / 'partial'
        rendered = 'kind: Deployment\n'
        with mock.patch.object(
            inventory.subprocess,
            'check_output',
            side_effect=[
                rendered,
                subprocess.CalledProcessError(1, 'kustomize'),
            ],
        ):
            with self.assertRaises(subprocess.CalledProcessError):
                inventory.capture(source, '/unused/kustomize', output)
        self.assertEqual(
            json.loads((output / 'inputs.json').read_text()), inputs
        )
        self.assertEqual(
            json.loads((output / 'rendered.json').read_text()),
            {inputs['profiles'][0]: rendered},
        )
        with self.assertRaisesRegex(ValueError, 'Incomplete'):
            inventory.discover(output)

    def test_capture_records_removed_cache_consumer_as_null(self):
        inputs = json.loads((self.path / 'inputs.json').read_text())
        source = self.path / 'source'
        for relative, content in {
            **inputs['sources'],
            **inputs['kustomizations'],
        }.items():
            if relative == inventory.CACHE_CONSUMER:
                continue
            path = source / relative
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(content)
        # The server repository prefix is combined with an explicit user tag;
        # requests without image or tfversion are rejected by the handler.
        config = source / 'frontend/server/configs.ts'
        config.parent.mkdir(parents=True, exist_ok=True)
        config.write_text(
            "VIEWER_TENSORBOARD_TF_IMAGE_NAME = 'tensorflow/tensorflow',"
        )
        output = self.path / 'captured'
        with (
            mock.patch.object(
                inventory.subprocess,
                'check_output',
                return_value='kind: Deployment',
            ),
            mock.patch.object(inventory.urllib.request, 'urlopen') as urlopen,
        ):
            urlopen.return_value.__enter__.return_value.read.return_value = (
                b'kind: Deployment'
            )
            result = inventory.capture(source, '/unused/kustomize', output)
        captured = json.loads((output / 'inputs.json').read_text())
        self.assertIn(inventory.CACHE_CONSUMER, captured['sources'])
        self.assertIsNone(captured['sources'][inventory.CACHE_CONSUMER])
        self.assertFalse(
            any(
                row['target'].startswith('runtime/cache/')
                for row in result['targets']
            )
        )
        self.assertNotIn(
            'tensorflow/tensorflow', [row['image'] for row in result['targets']]
        )

    def test_removed_cache_consumer_excludes_obsolete_config_default(self):
        self.edit(
            'inputs.json',
            lambda data: data['sources'].update(
                {inventory.CACHE_CONSUMER: None}
            ),
        )
        targets = inventory.discover(self.path)['targets']
        self.assertFalse(
            any(row['target'].startswith('runtime/cache/') for row in targets)
        )

    def test_absent_cache_evidence_key_is_not_an_absent_consumer(self):
        self.edit(
            'inputs.json',
            lambda data: data['sources'].pop(inventory.CACHE_CONSUMER),
        )
        with self.assertRaisesRegex(
            ValueError, 'Missing or unexpected inventory source'
        ):
            inventory.discover(self.path)

    def test_deployed_cache_requires_consumer_evidence(self):
        self.edit(
            'inputs.json',
            lambda data: data['sources'].update(
                {inventory.CACHE_CONSUMER: None}
            ),
        )
        self.edit(
            'rendered.json',
            lambda data: data.update(
                {
                    'manifests/kustomize/env/platform-agnostic': 'spec:\n  containers:\n  - image: ghcr.io/kubeflow/kfp-cache-server:v1\n'
                }
            ),
        )
        with self.assertRaisesRegex(
            ValueError, 'Missing deployed cache consumer'
        ):
            inventory.discover(self.path)

    def test_changed_cache_consumer_fails_closed(self):
        self.edit(
            'inputs.json',
            lambda data: data['sources'].update({inventory.CACHE_CONSUMER: ''}),
        )
        with self.assertRaisesRegex(ValueError, 'Cache image consumer changed'):
            inventory.discover(self.path)

    def test_missing_cache_default_fails_closed(self):
        self.edit(
            'inputs.json',
            lambda data: data['sources'].update(
                {inventory.SOURCE_PATHS[3]: '{}'}
            ),
        )
        with self.assertRaisesRegex(ValueError, 'Missing cache image default'):
            inventory.discover(self.path)

    def test_required_prerequisite_cannot_be_omitted(self):
        self.edit('rendered.json', lambda data: data.pop('prerequisite/istio'))
        with self.assertRaisesRegex(ValueError, 'Incomplete'):
            inventory.discover(self.path)

    def test_source_profile_cannot_be_omitted(self):
        self.edit(
            'inputs.json',
            lambda data: data['kustomizations'].update(
                {
                    'manifests/kustomize/env/aws/kustomization.yaml': 'resources: []'
                }
            ),
        )
        with self.assertRaisesRegex(ValueError, 'catalog differs'):
            inventory.discover(self.path)

    def test_runtime_defaults_are_not_all_menu_images(self):
        self.edit(
            'inputs.json',
            lambda data: data['sources'].update(
                {
                    inventory.SOURCE_PATHS[
                        3
                    ]: '{"CACHE_IMAGE":"registry/cache:v1"}',
                    inventory.SOURCE_PATHS[
                        4
                    ]: 'const defaultTensorflowImage = "tensorflow/tensorflow:1.13.2"',
                    inventory.SOURCE_PATHS[
                        5
                    ]: "const DEFAULT_TF_IMAGE = 'tensorflow/tensorflow:2.2.2';\n<MenuItem value={'tensorflow/tensorflow:1.7.1'} />",
                }
            ),
        )
        targets = inventory.discover(self.path)['targets']
        self.assertEqual(
            len([row for row in targets if row['scope'] == 'runtime']), 3
        )
        self.assertNotIn(
            'tensorflow/tensorflow:1.7.1', [row['image'] for row in targets]
        )
        self.assertEqual(len({row['target'] for row in targets}), len(targets))

    def test_legacy_repository_does_not_replace_standard(self):
        profile = inventory.LEGACY + 'db'
        self.edit(
            'inputs.json',
            lambda data: (
                data['profiles'].insert(0, profile),
                data['kustomizations'].update(
                    {profile + '/kustomization.yaml': 'resources: []'}
                ),
            ),
        )
        self.edit(
            'rendered.json',
            lambda data: data.update(
                {
                    profile: 'spec:\n  containers:\n  - image: example.org/controller:old\n'
                }
            ),
        )
        targets = inventory.discover(self.path)['targets']
        self.assertIn(
            'legacy/example.org/controller', [row['target'] for row in targets]
        )
        self.assertIn(
            'example.org/controller', [row['target'] for row in targets]
        )

    def test_runtime_category_survives_version_updates(self):
        source = inventory.SOURCE_PATHS[5]
        self.edit(
            'inputs.json',
            lambda data: data['sources'].update(
                {
                    source: "const DEFAULT_TF_IMAGE = 'tensorflow/tensorflow:2.2.2';"
                }
            ),
        )
        before = [
            row['target'] for row in inventory.discover(self.path)['targets']
        ]
        self.edit(
            'inputs.json',
            lambda data: data['sources'].update(
                {
                    source: "const DEFAULT_TF_IMAGE = 'tensorflow/tensorflow:2.20.0';"
                }
            ),
        )
        self.assertEqual(
            before,
            [row['target'] for row in inventory.discover(self.path)['targets']],
        )

    def test_empty_profiles_are_valid_but_missing_renders_are_not(self):
        profile = 'manifests/kustomize/env/cert-manager/base'
        self.edit(
            'inputs.json',
            lambda data: (
                data['profiles'].insert(0, profile),
                data['kustomizations'].update(
                    {profile + '/kustomization.yaml': 'resources: []'}
                ),
            ),
        )
        self.edit(
            'rendered.json',
            lambda data: data.update({profile: 'kind: Certificate'}),
        )
        self.assertEqual(inventory.discover(self.path)['profiles'][profile], [])

    def test_changed_prerequisite_installer_fails_closed(self):
        self.edit(
            'inputs.json',
            lambda data: data['sources'].update(
                {
                    inventory.SOURCE_PATHS[1]: data['sources'][
                        inventory.SOURCE_PATHS[1]
                    ].replace(
                        'community-distribution', 'different-distribution'
                    )
                }
            ),
        )
        with self.assertRaisesRegex(ValueError, 'installer location changed'):
            inventory.discover(self.path)

    def test_checksum_covers_inputs(self):
        before = inventory.discover(self.path)['input_sha256']
        self.edit(
            'inputs.json',
            lambda data: data['kustomizations'].update(
                {next(iter(data['kustomizations'])): 'resources: []\n# changed'}
            ),
        )
        self.assertNotEqual(
            before, inventory.discover(self.path)['input_sha256']
        )

    def test_symlink_rejected(self):
        (self.path / 'rendered.json').unlink()
        (self.path / 'rendered.json').symlink_to(self.path / 'inputs.json')
        with self.assertRaisesRegex(ValueError, 'regular files'):
            inventory.discover(self.path)

    def test_executors_cache_and_conditional_acme(self):
        images = inventory.extract_images("""
kind: ConfigMap
data:
  cacheImage: example.org/cache:v1
---
spec:
  containers:
  - image: example.org/controller:v1
    args:
    - --executor-image=example.org/executor:v1
    - --acme-http01-solver-image
    - example.org/solver:v1
""")
        self.assertEqual(
            images,
            {
                'example.org/cache:v1',
                'example.org/controller:v1',
                'example.org/executor:v1',
                'example.org/solver:v1',
            },
        )


if __name__ == '__main__':
    unittest.main()


class IstioPatchInventoryTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.path = Path(self.temp.name)
        write_inventory_fixture(self.path)
        self.inputs = json.loads((self.path / 'inputs.json').read_text())
        self.renders = json.loads((self.path / 'rendered.json').read_text())
        sources = self.inputs['sources']
        original = (
            'https://github.com/kubeflow/community-distribution/'
            + inventory.PREREQUISITES['istio']
            + '?ref=${KUBEFLOW_MANIFESTS_SHA}'
        )
        sources[inventory.SOURCE_PATHS[1]] = sources[
            inventory.SOURCE_PATHS[1]
        ].replace(original, inventory.ISTIO_OVERLAY)
        version = '1.31.4'
        values = {
            'global': {
                'tag': version,
                'hub': 'docker.io/istio',
                'proxy': {'image': 'proxyv2'},
                'proxy_init': {'image': 'proxyv2'},
                'variant': '',
            }
        }
        self.overlay = {
            'resources': [
                original.replace('${KUBEFLOW_MANIFESTS_SHA}', 'a' * 40)
            ],
            'images': [
                {'name': name, 'newTag': version}
                for name in sorted(inventory.ISTIO_REPOSITORIES)
            ],
            'configMapGenerator': [
                {
                    'name': 'istio-sidecar-injector',
                    'namespace': 'istio-system',
                    'behavior': 'merge',
                    'files': ['values=injector-values.json'],
                }
            ],
            'patches': [
                {
                    'target': {
                        'version': 'v1',
                        'kind': 'ConfigMap',
                        'name': 'istio-cni-config',
                        'namespace': 'kube-system',
                    },
                    'patch': yaml.safe_dump(
                        [
                            {
                                'op': 'replace',
                                'path': '/data/CURRENT_AGENT_VERSION',
                                'value': version,
                            }
                        ]
                    ),
                }
            ],
        }
        sources[inventory.ISTIO_INPUTS[0]] = yaml.safe_dump(self.overlay)
        sources[inventory.ISTIO_INPUTS[1]] = json.dumps(values)
        _, self.inputs['prerequisites'] = inventory._pins(sources)
        self.documents = istio_documents(values)

    def discover(self):
        self.renders['prerequisite/istio'] = yaml.safe_dump_all(self.documents)
        (self.path / 'inputs.json').write_text(json.dumps(self.inputs))
        (self.path / 'rendered.json').write_text(json.dumps(self.renders))
        return inventory.discover(self.path)

    def test_local_overlay_is_exact_scan_target(self):
        result = self.discover()
        self.assertEqual(
            self.inputs['prerequisites']['istio'], inventory.ISTIO_OVERLAY
        )
        self.assertEqual(
            result['profiles']['prerequisite/istio'],
            sorted(name + ':1.31.4' for name in inventory.ISTIO_REPOSITORIES),
        )

    def test_sourced_helper_overlay_rejects_unrecognized_targets(self):
        overlay = [*CI_ISTIO_COMMANDS[:2], inventory.ISTIO_LOCAL_APPLY]
        use_sourced_helper(self.inputs['sources'], *overlay)
        self.assertEqual(
            self.discover()['profiles']['prerequisite/istio'],
            sorted(name + ':1.31.4' for name in inventory.ISTIO_REPOSITORIES),
        )
        for target in ('another-install', 'istio-install'):
            with self.subTest(target=target):
                use_sourced_helper(
                    self.inputs['sources'],
                    *overlay,
                    inventory.CI_ISTIO_APPLY.format(target),
                )
                with self.assertRaisesRegex(
                    ValueError, 'installer location changed'
                ):
                    self.discover()

    def test_commented_overlay_command_does_not_select_the_overlay(self):
        use_sourced_helper(
            self.inputs['sources'],
            *CI_ISTIO_COMMANDS,
            '# ' + inventory.ISTIO_LOCAL_APPLY,
        )
        _, pins = inventory._pins(self.inputs['sources'])
        self.assertTrue(pins['istio'].endswith('?ref=' + 'a' * 40))

    def test_unrecognized_overlay_command_fails_closed(self):
        # The retained comment must not turn the overlay install into a
        # remote one.
        sources = self.inputs['sources']
        remote = (
            'https://github.com/kubeflow/community-distribution/'
            + inventory.PREREQUISITES['istio']
            + '?ref=${KUBEFLOW_MANIFESTS_SHA}'
        )
        sources[inventory.DEPLOY_INSTALLER] = sources[
            inventory.DEPLOY_INSTALLER
        ].replace(
            inventory.ISTIO_LOCAL_APPLY,
            f'# kubectl apply -k "{remote}"\n'
            + inventory.ISTIO_LOCAL_APPLY
            + ' # patched images',
        )
        with self.assertRaisesRegex(ValueError, 'installer location changed'):
            self.discover()

    def test_changed_injector_image_selectors_fail_closed(self):
        original = self.inputs['sources'][inventory.ISTIO_INPUTS[1]]
        for selector, value in (
            ('proxy', {'image': 'different-proxy'}),
            ('proxy_init', {'image': 'different-init'}),
            ('variant', 'distroless'),
            ('proxy', {}),
        ):
            with self.subTest(selector=selector, value=value):
                values = json.loads(original)
                values['global'][selector] = value
                encoded = json.dumps(values)
                self.inputs['sources'][inventory.ISTIO_INPUTS[1]] = encoded
                # Matching source and rendered values must not hide an image
                # absent from the static prerequisite scan inventory.
                self.documents[1]['data']['values'] = encoded
                with self.assertRaisesRegex(ValueError, 'injected image'):
                    inventory._pins(self.inputs['sources'])
                with self.assertRaisesRegex(ValueError, 'injected image'):
                    self.discover()

    def test_missing_overlay_input_fails_closed(self):
        del self.inputs['sources'][inventory.ISTIO_INPUTS[1]]
        with self.assertRaisesRegex(ValueError, 'inventory source'):
            self.discover()

    def test_stale_source_injection_tag_fails_closed(self):
        self.inputs['sources'][inventory.ISTIO_INPUTS[1]] = json.dumps(
            {'global': {'tag': '1.31.3', 'hub': 'docker.io/istio'}}
        )
        with self.assertRaisesRegex(ValueError, 'injected sidecar version'):
            self.discover()

    def test_rendered_images_and_injection_must_match_inputs(self):
        for index in range(3):
            with self.subTest(index=index):
                original = self.documents[index]
                self.documents[index] = json.loads(
                    json.dumps(original).replace('1.31.4', '1.31.3')
                )
                with self.assertRaisesRegex(ValueError, 'Rendered Istio'):
                    self.discover()
                self.documents[index] = original

    def test_overlay_base_must_match_installer_commit(self):
        self.overlay['resources'][0] = self.overlay['resources'][0].replace(
            'a' * 40, 'b' * 40
        )
        self.inputs['sources'][inventory.ISTIO_INPUTS[0]] = yaml.safe_dump(
            self.overlay
        )
        with self.assertRaisesRegex(ValueError, 'pinned prerequisite base'):
            self.discover()
