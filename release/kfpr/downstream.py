"""Check declared KFP constraints without installing downstream packages."""

import json
import re
import tomllib
import urllib.request
from http.client import HTTPException

from packaging.requirements import Requirement
from packaging.specifiers import SpecifierSet
from packaging.version import Version

from .context import ReleaseContext
from .prompts import confirm

PYPI = 'https://pypi.org/pypi/kubeflow/json'
MAIN = 'https://raw.githubusercontent.com/kubeflow/sdk/main/pyproject.toml'


def _requirements(url: str) -> tuple[str, list[str]]:
    with urllib.request.urlopen(url, timeout=10) as response:
        data = response.read(2_000_001)
        if len(data) > 2_000_000:
            raise ValueError('Unexpectedly large downstream metadata')
    if url == PYPI:
        info = json.loads(data)['info']
        version = Version(info['version'])
        return f'kubeflow {version} on PyPI', info['requires_dist']
    project = tomllib.loads(data.decode())['project']
    extra = project['optional-dependencies']['pipelines']
    return 'kubeflow/sdk main', project.get('dependencies', []) + extra


def _constraint(requirements: list[str]) -> SpecifierSet:
    if not isinstance(requirements, list):
        raise ValueError('Missing dependencies')
    constraints = []
    for entry in requirements:
        requirement = Requirement(entry)
        if requirement.name.lower() != 'kfp':
            continue
        if requirement.marker:
            # Do not infer compatibility for all platforms from this host.
            if not re.fullmatch(r'extra == "[^"]+"', str(requirement.marker)):
                raise ValueError('Conditional KFP requirement')
            if not requirement.marker.evaluate({'extra': 'pipelines'}):
                continue
        if requirement.url:
            raise ValueError('Direct URL dependency')
        constraints.append(requirement.specifier)
    if not constraints:
        raise ValueError('No KFP requirement')
    combined = SpecifierSet()
    for spec in constraints:
        combined &= spec
    return combined


def check_sdk(context: ReleaseContext, *, publishing: bool) -> None:
    """Warn early and require an explicit decision before publishing."""
    if context.runner.dry_run:
        print(
            '[dry-run] would check kubeflow[pipelines] on PyPI and kubeflow/sdk main'
        )
        return

    version = context.metadata.tag
    warnings = []
    for url in (PYPI, MAIN):
        try:
            source, requirements = _requirements(url)
            constraint = _constraint(requirements)
            allowed = Version(version) in constraint
        except (
            OSError,
            HTTPException,
            ValueError,
            TypeError,
            KeyError,
        ) as error:
            warnings.append(f'Cannot verify {url} ({type(error).__name__})')
            continue
        if not allowed:
            warnings.append(
                f'{source} requires kfp{constraint}, excluding {version}'
            )

    if not warnings:
        context.sdk_warning_ack = None
        print(
            f'kubeflow[pipelines] on PyPI and kubeflow/sdk main allow KFP {version}.'
        )
        return

    print(f'WARNING: downstream compatibility for KFP {version}')
    for warning in warnings:
        print(f'  {warning}')
    print(
        'Coordinate with https://github.com/kubeflow/sdk/issues and document any limitation in the SDK release notes.'
    )
    evidence = (version, *warnings)
    if publishing and context.sdk_warning_ack != evidence:
        confirm(
            f'Acknowledge the kubeflow/sdk warning and publish KFP {version} anyway?'
        )
        context.sdk_warning_ack = evidence
