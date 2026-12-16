"""Source-derived deployment, runtime-default and prerequisite image
inventory."""

import hashlib
import json
import os
import re
import subprocess
import urllib.request
from collections.abc import Mapping
from pathlib import Path
from typing import Any

import yaml

DEPLOY_INSTALLER = '.github/resources/scripts/deploy-kfp.sh'
CI_ISTIO_INSTALLER = '.github/resources/scripts/ci-istio.sh'
_BASE_SOURCE_PATHS = (
    'manifests/kustomize',
    DEPLOY_INSTALLER,
    'backend/Makefile',
    'backend/src/apiserver/config/config.json',
    'backend/src/crd/controller/viewer/reconciler/reconciler.go',
    'frontend/src/components/viewers/Tensorboard.tsx',
    'backend/src/cache/server/mutation.go',
)
SOURCE_PATHS = (*_BASE_SOURCE_PATHS, CI_ISTIO_INSTALLER)
CACHE_CONSUMER = SOURCE_PATHS[6]
ISTIO_OVERLAY = 'manifests/kustomize/third-party/istio/install'
ISTIO_LOCAL_APPLY = 'kubectl apply -k "' + ISTIO_OVERLAY + '"'
ISTIO_INPUTS = (
    ISTIO_OVERLAY + '/kustomization.yaml',
    ISTIO_OVERLAY + '/injector-values.json',
)
ISTIO_REPOSITORIES = {
    'docker.io/istio/install-cni',
    'docker.io/istio/pilot',
    'docker.io/istio/proxyv2',
}


def _local_istio(sources, sha):
    """Validate the bounded local image patch and its injection settings."""
    overlay = yaml.safe_load(sources[ISTIO_INPUTS[0]])
    expected = (
        'https://github.com/kubeflow/community-distribution/'
        + PREREQUISITES['istio']
        + '?ref='
        + sha
    )
    if overlay.get('resources') != [expected]:
        raise ValueError('Istio overlay must use the pinned prerequisite base')
    images = overlay.get('images', [])
    if (
        len(images) != 3
        or {i.get('name') for i in images} != ISTIO_REPOSITORIES
        or any(set(i) != {'name', 'newTag'} for i in images)
    ):
        raise ValueError(
            'Istio overlay requires exactly the three runtime image overrides'
        )
    versions = {i['newTag'] for i in images}
    if len(versions) != 1 or not re.fullmatch(
        r'1\.31\.[0-9]+', next(iter(versions))
    ):
        raise ValueError(
            'Istio patch images must share the compatible 1.31 version'
        )
    version = next(iter(versions))
    values = json.loads(sources[ISTIO_INPUTS[1]])
    if (
        values.get('global', {}).get('tag') != version
        or values['global'].get('hub') != 'docker.io/istio'
    ):
        raise ValueError(
            'Istio injected sidecar version differs from runtime images'
        )
    global_values = values['global']
    if (
        any(
            not isinstance(global_values.get(selector), dict)
            or global_values[selector].get('image') != 'proxyv2'
            for selector in ('proxy', 'proxy_init')
        )
        or global_values.get('variant', '') != ''
    ):
        raise ValueError(
            'Istio injected image selectors must use proxyv2 without a variant'
        )
    if overlay.get('configMapGenerator') != [
        {
            'name': 'istio-sidecar-injector',
            'namespace': 'istio-system',
            'behavior': 'merge',
            'files': ['values=injector-values.json'],
        }
    ]:
        raise ValueError('Istio injector must consume the retained values file')
    patches = overlay.get('patches', [])
    target = {
        'version': 'v1',
        'kind': 'ConfigMap',
        'name': 'istio-cni-config',
        'namespace': 'kube-system',
    }
    if (
        len(patches) != 1
        or patches[0].get('target') != target
        or yaml.safe_load(patches[0].get('patch', ''))
        != [
            {
                'op': 'replace',
                'path': '/data/CURRENT_AGENT_VERSION',
                'value': version,
            }
        ]
    ):
        raise ValueError('Istio CNI version differs from runtime images')
    return version, values


def _validate_istio_render(sources, rendered, sha):
    version, values = _local_istio(sources, sha)
    images = {
        image
        for image in extract_images(rendered)
        if repository_name(image) in ISTIO_REPOSITORIES
    }
    if images != {name + ':' + version for name in ISTIO_REPOSITORIES}:
        raise ValueError(
            'Rendered Istio images differ from the retained overlay'
        )
    maps = {
        d['metadata']['name']: d
        for d in yaml.safe_load_all(rendered)
        if d and d.get('kind') == 'ConfigMap'
    }
    if (
        json.loads(
            maps.get('istio-sidecar-injector', {})
            .get('data', {})
            .get('values', '{}')
        )
        != values
        or maps.get('istio-cni-config', {})
        .get('data', {})
        .get('CURRENT_AGENT_VERSION')
        != version
    ):
        raise ValueError(
            'Rendered Istio injection or CNI settings differ from retained inputs'
        )


LEGACY = 'manifests/kustomize/base/metadata/overlays/'
PREREQUISITES = {
    'istio': 'common/istio/istio-install/base',
    'profiles': 'applications/dashboard/upstream/profile-controller/overlays/kubeflow',
}
CI_ISTIO_BASE = (
    'local base=https://github.com/kubeflow/community-distribution/common/istio'
)
CI_ISTIO_APPLY = 'kubectl apply -k "$base/{}/base?ref=$KUBEFLOW_MANIFESTS_SHA"'
CI_ISTIO_INSTALL = CI_ISTIO_APPLY.format('istio-install')
DISTRIBUTION_APPLY = (
    'kubectl apply -k "https://github.com/kubeflow/community-distribution/'
    '{}?ref=${{KUBEFLOW_MANIFESTS_SHA}}"'
)
# The deployment script may apply these inline; they deploy no images.
INLINE_ISTIO_SETUP = frozenset(
    DISTRIBUTION_APPLY.format('common/istio/' + target + '/base')
    for target in ('istio-crds', 'istio-namespace')
)
INSTALLER_CHANGED = (
    'Prerequisite installer location changed; update the inventory parser'
)
# These targets deploy no images; any other target needs inventory support.
CI_ISTIO_SETUP = frozenset(
    CI_ISTIO_APPLY.format(target)
    for target in ('istio-crds', 'istio-namespace')
)


def repository_name(image):
    name = image.split('@', 1)[0]
    return name.rsplit(':', 1)[0] if ':' in name.rsplit('/', 1)[-1] else name


def extract_images(rendered):
    """Read pod images and explicit executor, cache and ACME image settings."""
    images = set()

    def visit(node):
        if isinstance(node, dict):
            for key, value in node.items():
                if key in ('containers', 'initContainers') and isinstance(
                    value, list
                ):
                    for container in value:
                        if not isinstance(container, dict):
                            continue
                        if container.get('image'):
                            images.add(container['image'])
                        args = container.get('args', [])
                        if not isinstance(args, list):
                            raise ValueError(
                                'Invalid container arguments; provide a YAML list'
                            )
                        for index, arg in enumerate(args):
                            for flag in (
                                '--executor-image',
                                '--acme-http01-solver-image',
                            ):
                                if arg == flag:
                                    if (
                                        index + 1 >= len(args)
                                        or not args[index + 1]
                                        or args[index + 1].startswith('-')
                                    ):
                                        raise ValueError(
                                            'Missing image argument; set '
                                            + flag
                                        )
                                    images.add(args[index + 1])
                                elif isinstance(arg, str) and arg.startswith(
                                    flag + '='
                                ):
                                    images.add(arg.split('=', 1)[1])
                if key == 'cacheImage' and isinstance(value, str) and value:
                    images.add(value)
                visit(value)
        elif isinstance(node, list):
            for value in node:
                visit(value)

    for document in yaml.safe_load_all(rendered):
        visit(document)
    if any(
        not isinstance(image, str) or not image or '{{' in image
        for image in images
    ):
        raise ValueError('Unresolved deployed image; render all image settings')
    return images


KUSTOMIZATION_FILES = (
    'kustomization.yaml',
    'kustomization.yml',
    'Kustomization',
)


def kustomization_directories(source: str | os.PathLike[str]) -> list[str]:
    source = Path(source)
    return sorted(
        {
            str(path.parent.relative_to(source))
            for root in ('manifests/kustomize/env', LEGACY.rstrip('/'))
            for filename in KUSTOMIZATION_FILES
            for path in (source / root).rglob(filename)
        }
    )


class _KustomizationLoader(yaml.SafeLoader):
    """Expand merge keys and read `=` and dates as strings, as kustomize does.

    The YAML 1.1 safe loader cannot construct `=`, which the legacy
    metadata overlay uses as a replacement delimiter, and it turns a
    path such as `2026-12-16` into a date.
    """


for _tag in ('tag:yaml.org,2002:value', 'tag:yaml.org,2002:timestamp'):
    _KustomizationLoader.add_constructor(
        _tag, _KustomizationLoader.construct_yaml_str
    )


def _read_inside(source: Path, path: Path) -> str:
    """Read a kustomization file that resolves inside the source checkout.

    The saved text becomes uploaded evidence, so a symlink must not copy
    a file from elsewhere on the machine into it.
    """
    if not path.resolve().is_relative_to(source.resolve()):
        raise ValueError(
            f'Kustomization {path.relative_to(source)} resolves outside '
            'the source checkout'
        )
    return path.read_text()


# Fields the inventory reads. kustomize matches field names in any case.
_FIELDS = ('kind', 'resources', 'bases', 'components')


def _kustomization(path: str, text: str) -> dict[str, Any]:
    """Return the fields of a kustomization, keyed in lower case.

    kustomize keeps only one of two spellings of a field, such as
    `components` and `Components`, by an ordering the inventory does not
    reproduce, so a second spelling of a field it reads is rejected.
    """
    document = yaml.load(text, Loader=_KustomizationLoader) or {}
    if not isinstance(document, dict):
        raise ValueError(f'Invalid kustomization {path}; expected a mapping')
    fields = {}
    for key, value in document.items():
        name = str(key).lower()
        if name in fields and name in _FIELDS:
            raise ValueError(
                f'Ambiguous kustomization field {name} in {path}; '
                'spell each field once'
            )
        fields[name] = value
    return fields


def _documents(kustomizations: Mapping[str, str]) -> dict[str, dict[str, Any]]:
    return {
        str(Path(path).parent): _kustomization(path, text)
        for path, text in kustomizations.items()
    }


def _references(directory: str, document: dict[str, Any]) -> list[str]:
    """Return the local paths a kustomization loads, relative to source."""
    paths = []
    for field in ('resources', 'bases', 'components'):
        for entry in document.get(field) or []:
            if not isinstance(entry, str):
                continue
            path = os.path.normpath(os.path.join(directory, entry))
            if not os.path.isabs(path) and path.split(os.sep)[0] != '..':
                paths.append(path)
    return paths


def kustomization_dependencies(
    source: str | os.PathLike[str], kustomizations: Mapping[str, str]
) -> tuple[dict[str, str], dict[str, str]]:
    """Read the local kustomizations the catalog loads from outside itself.

    A profile can include a Component through a base such as
    `manifests/kustomize/base/installs/generic`, so the inventory keeps
    every local kustomization the catalog reaches. kustomize follows
    symlinks, so each symlinked directory reference is also returned
    with the directory it resolves to.
    """
    source = Path(source)
    root = source.resolve()
    documents = _documents(kustomizations)
    dependencies, aliases = {}, {}
    pending = list(documents)
    while pending:
        directory = pending.pop()
        for path in _references(directory, documents[directory]):
            real = os.path.relpath((source / path).resolve(), root)
            files = [
                source / real / name
                for name in KUSTOMIZATION_FILES
                if (source / real / name).is_file()
            ]
            if real.split(os.sep)[0] == '..' or not files:
                continue
            if real != path:
                aliases[path] = real
            if real in documents:
                continue
            for file in files:
                name = str(file.relative_to(source))
                dependencies[name] = _read_inside(source, file)
            first = str(files[0].relative_to(source))
            documents[real] = _kustomization(first, dependencies[first])
            pending.append(real)
    return dependencies, aliases


def _profiles(
    kustomizations: Mapping[str, str],
    dependencies: Mapping[str, str],
    aliases: Mapping[str, str],
) -> tuple[list[str], list[str]]:
    """Return the build roots and the Components that none of them load."""
    catalog = _documents(kustomizations)
    documents = {**_documents(dependencies), **catalog}
    components = {
        directory
        for directory, document in catalog.items()
        if document.get('kind') == 'Component'
    }
    profiles = sorted(set(catalog) - components)
    reached, pending = set(profiles), list(profiles)
    while pending:
        directory = pending.pop()
        for path in _references(directory, documents[directory]):
            path = aliases.get(path, path)
            if path in documents and path not in reached:
                reached.add(path)
                pending.append(path)
    return profiles, sorted(components - reached)


def build_profiles(
    kustomizations: Mapping[str, str],
    dependencies: Mapping[str, str],
    aliases: Mapping[str, str],
) -> list[str]:
    """Return the kustomization directories to build, without Components.

    A Component can patch resources that only the including overlay
    provides, so kustomize cannot build it alone. Its images are
    rendered through the profiles that load it, directly or through
    bases and other Components; an unloaded Component fails.
    """
    profiles, unincluded = _profiles(kustomizations, dependencies, aliases)
    if unincluded:
        raise ValueError(
            'Kustomize Component not included by any inventoried profile: '
            + ', '.join(unincluded)
            + '; include it from a profile or update the inventory parser'
        )
    return profiles


def _match(pattern, text, label):
    matches = re.findall(pattern, text, re.MULTILINE)
    if len(matches) != 1:
        raise ValueError(
            'Cannot identify ' + label + '; update the inventory parser'
        )
    return matches[0]


def _istio_installer_path(installer):
    if re.search(
        r'^source "\$\{C_DIR\}/ci-istio\.sh"[ \t]*$', installer, re.MULTILINE
    ):
        return CI_ISTIO_INSTALLER
    return DEPLOY_INSTALLER


def _kubectl_commands(installer):
    lines = (line.strip() for line in installer.splitlines())
    return {
        line for line in lines if 'kubectl' in line and not line.startswith('#')
    }


def _applies_local_istio(installer):
    """Report whether an executable command applies the local overlay."""
    commands = {
        command
        for command in _kubectl_commands(installer)
        if ISTIO_OVERLAY in command
    }
    # Any other form could be read as a remote install the shell never runs.
    if commands - {ISTIO_LOCAL_APPLY}:
        raise ValueError(INSTALLER_CHANGED)
    return bool(commands)


def _known_istio_helper(helper, install):
    """Accept only statements the inventory accounts for, in a fixed shape.

    Any other statement could change what the known commands deploy.
    """
    statements = [
        line.strip()
        for line in helper.splitlines()
        if line.strip() and not line.strip().startswith('#')
    ]
    if len(statements) < 4:
        return False
    pin, opener, *body, closer = statements
    allowed = {ISTIO_LOCAL_APPLY}
    if body[0] == CI_ISTIO_BASE:
        body = body[1:]
        allowed = CI_ISTIO_SETUP | {install}
    return (
        pin.startswith('KUBEFLOW_MANIFESTS_SHA=')
        and (opener, closer) == ('apply_ci_istio() {', '}')
        and install in body
        and set(body) <= allowed
    )


def _pins(sources):
    installer = sources[DEPLOY_INSTALLER]
    istio_path = _istio_installer_path(installer)
    istio_installer = sources[istio_path]
    assignment = r'^[ \t]*KUBEFLOW_MANIFESTS_SHA=(.*)$'
    pin = _match(assignment, istio_installer, 'prerequisite commit')
    sha_match = re.fullmatch(r"([\"'])([0-9a-f]{40})\1[ \t]*", pin)
    if not sha_match or (
        istio_path == CI_ISTIO_INSTALLER
        and re.search(assignment, installer, re.MULTILINE)
    ):
        raise ValueError(
            'Cannot identify prerequisite commit; update the inventory parser'
        )
    sha = sha_match[2]
    version = _match(
        r'^CERT_MANAGER_VERSION\s*\?=\s*(v[0-9]+\.[0-9]+\.[0-9]+)\s*$',
        sources[SOURCE_PATHS[2]],
        'cert-manager version',
    )
    local_istio = _applies_local_istio(istio_installer)
    sourced = istio_path == CI_ISTIO_INSTALLER
    if sourced and not (
        re.search(r'^[ \t]*apply_ci_istio[ \t]*$', installer, re.MULTILINE)
        and _known_istio_helper(
            istio_installer,
            ISTIO_LOCAL_APPLY if local_istio else CI_ISTIO_INSTALL,
        )
    ):
        raise ValueError(INSTALLER_CHANGED)
    if local_istio:
        _local_istio(sources, sha)
    # Compare whole commands: a trailing comment can hold a URL that kubectl
    # never receives, and an added distribution target would go unscanned.
    required = {
        DISTRIBUTION_APPLY.format(path)
        for name, path in PREREQUISITES.items()
        if not (name == 'istio' and (local_istio or sourced))
    }
    applied = {
        command
        for command in _kubectl_commands(installer)
        if 'community-distribution' in command
    }
    if not required <= applied <= required | INLINE_ISTIO_SETUP:
        raise ValueError(INSTALLER_CHANGED)
    certificate_url = (
        'https://github.com/cert-manager/cert-manager/releases/download/'
        '$(CERT_MANAGER_VERSION)/cert-manager.yaml'
    )
    if certificate_url not in sources[SOURCE_PATHS[2]]:
        raise ValueError(
            'Certificate installer location changed; update the inventory parser'
        )
    return sha, {
        **{
            name: ISTIO_OVERLAY
            if name == 'istio' and local_istio
            else 'https://github.com/kubeflow/community-distribution/'
            + path
            + '?ref='
            + sha
            for name, path in PREREQUISITES.items()
        },
        'cert-manager': 'https://github.com/cert-manager/cert-manager/releases/download/'
        + version
        + '/cert-manager.yaml',
    }


def _digest(data):
    return hashlib.sha256(data).hexdigest()


def capture(source, kustomize, output):
    """Preserve inputs before deriving targets; no image pulls or scans."""
    source, output = Path(source), Path(output)
    missing = [
        path
        for path in _BASE_SOURCE_PATHS[1:]
        if path != CACHE_CONSUMER and not (source / path).is_file()
    ]
    if missing:
        raise ValueError(
            'Missing inventory source: '
            + ', '.join(missing)
            + '; fetch the complete source or update the inventory parser for the new source layout'
        )
    output.mkdir(parents=True, exist_ok=False)
    sources = {
        path: (source / path).read_text() if (source / path).is_file() else None
        for path in _BASE_SOURCE_PATHS[1:]
    }
    istio_path = _istio_installer_path(sources[DEPLOY_INSTALLER])
    if istio_path == CI_ISTIO_INSTALLER:
        if not (source / istio_path).is_file():
            raise ValueError(
                f'Missing inventory source: {istio_path}; fetch the complete source'
            )
        sources[istio_path] = (source / istio_path).read_text()
    if _applies_local_istio(sources[istio_path]):
        sources.update(
            {path: (source / path).read_text() for path in ISTIO_INPUTS}
        )
    kustomizations = {
        str(path.relative_to(source)): _read_inside(source, path)
        for directory in kustomization_directories(source)
        for path in (source / directory).iterdir()
        if path.name in KUSTOMIZATION_FILES
    }
    dependencies, aliases = kustomization_dependencies(source, kustomizations)
    profiles, _ = _profiles(kustomizations, dependencies, aliases)
    _, prerequisites = _pins(sources)
    catalog = {
        'sources': sources,
        'kustomizations': kustomizations,
        'dependencies': dependencies,
        'aliases': aliases,
        'profiles': profiles,
        'prerequisites': prerequisites,
    }
    (output / 'inputs.json').write_text(json.dumps(catalog, sort_keys=True))
    renders = {}
    try:
        # Check after saving the inputs so the failure can be replayed.
        build_profiles(kustomizations, dependencies, aliases)
        for profile in profiles:
            renders[profile] = subprocess.check_output(
                [
                    str(kustomize),
                    'build',
                    '--load-restrictor',
                    'LoadRestrictionsNone',
                    str(source / profile),
                ],
                text=True,
                timeout=300,
            )
        for name, url in catalog['prerequisites'].items():
            if name == 'cert-manager':
                with urllib.request.urlopen(url, timeout=60) as response:
                    renders['prerequisite/' + name] = response.read().decode()
            else:
                renders['prerequisite/' + name] = subprocess.check_output(
                    [
                        str(kustomize),
                        'build',
                        str(source / url) if url == ISTIO_OVERLAY else url,
                    ],
                    text=True,
                    timeout=300,
                )
    finally:
        # Failed collection retains completed renders without qualifying them.
        (output / 'rendered.json').write_text(
            json.dumps(renders, sort_keys=True)
        )
    return discover(output)


def discover(output):
    """Recompute expected targets from preserved source and rendered inputs."""
    output = Path(output)
    if output.is_symlink() or {p.name for p in output.iterdir()} != {
        'inputs.json',
        'rendered.json',
    }:
        raise ValueError(
            'Invalid inventory evidence files; collect fresh inventory'
        )
    if any(p.is_symlink() or not p.is_file() for p in output.iterdir()):
        raise ValueError('Inventory evidence must be regular files')
    inputs = json.loads((output / 'inputs.json').read_text())
    renders = json.loads((output / 'rendered.json').read_text())
    sources = inputs['sources']
    profiles = inputs['profiles']
    if (
        not isinstance(profiles, list)
        or profiles != sorted(set(profiles))
        or not profiles
    ):
        raise ValueError('Missing profile inventory; collect fresh inventory')
    if any(
        not (p.startswith('manifests/kustomize/env/') or p.startswith(LEGACY))
        or '..' in Path(p).parts
        for p in profiles
    ):
        raise ValueError('Invalid profile path; collect fresh inventory')
    if not {
        'manifests/kustomize/env/platform-agnostic',
        'manifests/kustomize/env/platform-agnostic-multi-user',
    } <= set(profiles):
        raise ValueError('Missing standard profiles; collect fresh inventory')
    if profiles != build_profiles(
        inputs['kustomizations'],
        inputs.get('dependencies', {}),
        inputs.get('aliases', {}),
    ):
        raise ValueError(
            'Profile catalog differs from source kustomizations; collect fresh inventory'
        )
    if any(
        not isinstance(content, str)
        and not (path == CACHE_CONSUMER and content is None)
        for path, content in sources.items()
    ):
        raise ValueError(
            'Invalid inventory source content; collect fresh inputs'
        )
    expected_sources = set(_BASE_SOURCE_PATHS[1:])
    istio_path = _istio_installer_path(sources.get(DEPLOY_INSTALLER, ''))
    expected_sources.add(istio_path)
    if _applies_local_istio(sources.get(istio_path, '')):
        expected_sources.update(ISTIO_INPUTS)
    if set(sources) != expected_sources:
        raise ValueError(
            'Missing or unexpected inventory source; collect complete inputs or update the parser for the new source layout'
        )
    sha, pins = _pins(sources)
    if inputs['prerequisites'] != pins or set(renders) != set(profiles) | {
        'prerequisite/' + name for name in pins
    }:
        raise ValueError(
            'Incomplete inventory renders; collect every profile and prerequisite'
        )
    if pins['istio'] == ISTIO_OVERLAY:
        _validate_istio_render(sources, renders['prerequisite/istio'], sha)
    targets = {}

    def add(image, scope, profile, role=None):
        repo = repository_name(image)
        target = (
            repo
            if scope == 'deployment'
            else scope + '/' + (role + '/' if role else '') + repo
        )
        key = (target, image)
        record = targets.setdefault(
            key,
            {'image': image, 'scope': scope, 'target': target, 'profiles': []},
        )
        record['profiles'].append(profile)

    for profile, rendered in sorted(renders.items()):
        scope = (
            'prerequisite'
            if profile.startswith('prerequisite/')
            else 'legacy'
            if profile.startswith(LEGACY)
            else 'deployment'
        )
        for image in sorted(extract_images(rendered)):
            add(image, scope, profile)
    cache_consumer = sources[CACHE_CONSUMER]
    cache_deployed = any(
        repository_name(row['image'])
        in (
            'ghcr.io/kubeflow/kfp-cache-server',
            'gcr.io/ml-pipeline/cache-server',
        )
        for row in targets.values()
    )
    if cache_consumer is None:
        if cache_deployed:
            raise ValueError(
                'Missing deployed cache consumer source; collect complete inputs'
            )
    else:
        if not re.search(r'os\.LookupEnv\("CACHE_IMAGE"\)', cache_consumer):
            raise ValueError(
                'Cache image consumer changed; update the inventory parser'
            )
        config = json.loads(sources[SOURCE_PATHS[3]])
        if (
            not isinstance(config.get('CACHE_IMAGE'), str)
            or not config['CACHE_IMAGE']
        ):
            raise ValueError(
                'Missing cache image default; update the inventory parser for the new configuration'
            )
        add(config['CACHE_IMAGE'], 'runtime', SOURCE_PATHS[3], 'cache')
    for path, pattern, role in (
        (
            SOURCE_PATHS[4],
            r'const defaultTensorflowImage\s*=\s*"([^"]+)"',
            'viewer',
        ),
        (
            SOURCE_PATHS[5],
            r"const DEFAULT_TF_IMAGE\s*=\s*'([^']+)'",
            'tensorboard',
        ),
    ):
        add(
            _match(pattern, sources[path], role + ' default'),
            'runtime',
            path,
            role,
        )
    rows = sorted(
        targets.values(), key=lambda row: (row['target'], row['image'])
    )
    return {
        'profiles': {
            name: sorted(extract_images(data))
            for name, data in sorted(renders.items())
        },
        'targets': rows,
        'input_sha256': {
            name: _digest((output / name).read_bytes())
            for name in ('inputs.json', 'rendered.json')
        },
    }
