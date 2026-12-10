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

import contextlib
import ipaddress
import logging
import pathlib
import re
import shutil
import subprocess
import sys
import tempfile
import warnings
from typing import List, Optional, Sequence
from urllib.parse import urlsplit

import click

_DOCKER_IS_PRESENT = True
try:
    import docker
except ImportError:
    _DOCKER_IS_PRESENT = False

import kfp as kfp
from kfp.dsl import component_factory, kfp_config, utils

_REQUIREMENTS_TXT = 'runtime-requirements.txt'

_DOCKERFILE = 'Dockerfile'

_DOCKERFILE_TEMPLATE = """
FROM {base_image}

WORKDIR {component_root_dir}
COPY {requirements_file} {requirements_file}
RUN pip install {index_urls}--no-cache-dir -r {requirements_file}
{maybe_copy_packages}
RUN pip install {index_urls}--no-cache-dir {package_paths}
COPY . .
"""

_DOCKERIGNORE = '.dockerignore'

# Location in which to write out shareable YAML for components.
_COMPONENT_METADATA_DIR = 'component_metadata'

_DOCKERIGNORE_TEMPLATE = f"""
{_COMPONENT_METADATA_DIR}/
"""

_HTTP_URL_START_PATTERN = re.compile(r'(?:git\+)?https?://', re.IGNORECASE)


def _has_unsafe_dependency_url(value: str) -> bool:
    # Pip joins continued requirement lines before interpreting the URL.
    logical_value = re.sub(r'\\\r?\n', '', value)
    for match in _HTTP_URL_START_PATTERN.finditer(logical_value):
        try:
            url = urlsplit(logical_value[match.start() :])
            if not url.hostname or url.port == 0:
                return True
        except ValueError:
            return True
        if url.username is not None or url.password is not None or url.query:
            return True
    return False


def _is_valid_trusted_host(value: str) -> bool:
    if not isinstance(value, str):
        return False
    # A bare IPv6 address has no port. Brackets disambiguate an IPv6 port.
    if not value.startswith('[') and value.count(':') > 1:
        ipv6 = value
    else:
        match = re.fullmatch(
            r'(?:([A-Za-z0-9._-]+)|\[([^\[\]]+)\])(?::0*([0-9]{1,5}))?',
            value,
        )
        if not match:
            return False
        hostname, ipv6, port = match.groups()
        if port is not None and not 1 <= int(port) <= 65535:
            return False
    if ipv6 is not None:
        # IPv6Address permits arbitrary text as a scope ID.
        _, separator, scope = ipv6.partition('%')
        if separator and not re.fullmatch(r'[A-Za-z0-9_.-]+', scope):
            return False
        try:
            ipaddress.IPv6Address(ipv6)
        except ipaddress.AddressValueError:
            return False
        return True
    labels = hostname.removesuffix('.').split('.')
    return all(
        label and len(label) <= 63 and label[0] != '-' and label[-1] != '-'
        for label in labels
    )


# Location at which v2 Python function-based components will stored
# in containerized components.
_COMPONENT_ROOT_DIR = pathlib.Path('/usr/local/src/kfp/components')


class ComponentBuildError(Exception):
    pass


@contextlib.contextmanager
def _registered_modules():
    registered_modules = {}
    component_factory.REGISTERED_MODULES = registered_modules
    try:
        yield registered_modules
    except component_factory.TrustedHostTypeError as error:
        raise click.ClickException(str(error)) from error
    finally:
        component_factory.REGISTERED_MODULES = None


class ComponentBuilder:
    """Helper class for building containerized v2 KFP components."""

    def __init__(
        self,
        context_directory: pathlib.Path,
        kfp_package_path: Optional[pathlib.Path] = None,
        component_filepattern: str = '**/*.py',
        additional_package_paths: Optional[Sequence[pathlib.Path]] = None,
    ):
        """ComponentBuilder builds containerized components.

        Args:
            context_directory: Directory containing one or more Python files
            with one or more KFP v2 components.
            kfp_package_path: Path to a pip-installable location for KFP.
                This can either be pointing to KFP SDK root directory located in
                a local clone of the KFP repo, or a git+https location.
                If left empty, defaults to KFP on PyPI.
            component_filepattern: File pattern used to discover components.
            additional_package_paths: Additional local pip-installable paths to
                build and install with KFP.
        """
        self._context_directory = context_directory
        self._dockerfile = self._context_directory / _DOCKERFILE
        self._component_filepattern = component_filepattern
        self._components: List[
            component_factory.component_factory.ComponentInfo
        ] = []

        # This is only set if we need to install KFP from local copy.
        self._maybe_copy_kfp_package = ''
        self._maybe_copy_additional_packages = ''
        self._additional_package_paths = []

        self._component_files = [
            file
            for file in self._context_directory.glob(
                self._component_filepattern
            )
            if file.is_file()
        ]

        self._base_image = None
        self._target_image = None
        self._pip_index_urls = None
        self._pip_trusted_hosts = None
        self._load_components()
        self.validate_dependency_urls()

        if kfp_package_path is None:
            self._kfp_package_path = f'kfp=={kfp.__version__}'
        elif kfp_package_path.is_dir():
            self._kfp_package_path = self._build_local_package(kfp_package_path)
            self._maybe_copy_kfp_package = (
                'COPY {wheel_name} {wheel_name}'.format(
                    wheel_name=self._kfp_package_path
                )
            )
        else:
            self._kfp_package_path = kfp_package_path

        for package_path in additional_package_paths or []:
            if package_path.is_dir():
                wheel_name = self._build_local_package(package_path)
            else:
                wheel_name = package_path.name
                destination = self._context_directory / wheel_name
                if package_path.resolve() != destination.resolve():
                    shutil.copy(package_path, destination)
            self._additional_package_paths.append(wheel_name)
            self._maybe_copy_additional_packages += (
                f'COPY {wheel_name} {wheel_name}\n'
            )

        logging.info(
            f'Building component using KFP package path: {str(self._kfp_package_path)}'
        )

        self._context_directory_files = [
            file.name
            for file in self._context_directory.glob('*')
            if file.is_file()
        ]

    def _build_local_package(self, package_path: pathlib.Path) -> str:
        logging.info(f'Building local package from {package_path}')
        temp_dir = pathlib.Path(tempfile.mkdtemp())
        try:
            subprocess.run(
                [
                    sys.executable,
                    '-m',
                    'pip',
                    'wheel',
                    '--no-deps',
                    '--wheel-dir',
                    str(temp_dir),
                    str(package_path),
                ],
                check=True,
            )
            wheel_files = list(temp_dir.glob('*.whl'))
            if len(wheel_files) != 1:
                logging.error(
                    f'Failed to find one built wheel under {temp_dir}'
                )
                raise sys.exit(1)
            wheel_file = wheel_files[0]
            shutil.copy(wheel_file, self._context_directory)
            return wheel_file.name
        except subprocess.CalledProcessError as e:
            logging.error(f'Failed to build local package:\n{e}')
            raise sys.exit(1)
        finally:
            logging.info(f'Cleaning up temporary directory {temp_dir}')
            shutil.rmtree(temp_dir)

    def _load_components(self):
        if not self._component_files:
            logging.error(
                f'No component files found matching pattern `{self._component_filepattern}` in directory {self._context_directory}'
            )
            raise sys.exit(1)

        for python_file in self._component_files:
            with _registered_modules() as component_modules:
                module_name = python_file.name[: -len('.py')]
                module_directory = python_file.parent
                utils.load_module(
                    module_name=module_name, module_directory=module_directory
                )

                python_file = str(python_file)

                logging.info(
                    f'Found {len(component_modules)} component(s) in file {python_file}:'
                )
                for name, component in component_modules.items():
                    logging.info('Found component %s', name)
                    self._components.append(component)

        base_images = {info.base_image for info in self._components}
        target_images = {info.target_image for info in self._components}

        if len(base_images) != 1:
            logging.error(
                f'Found {len(base_images)} unique base_image values {base_images}. Components must specify the same base_image and target_image.'
            )
            raise sys.exit(1)

        self._base_image = base_images.pop()
        if self._base_image is None:
            logging.error(
                'Did not find a base_image specified in any of the'
                ' components. A base_image must be specified in order to'
                ' build the component.'
            )
            raise sys.exit(1)
        logging.info(f'Using base image: {self._base_image}')

        if len(target_images) != 1:
            logging.error(
                f'Found {len(target_images)} unique target_image values {target_images}. Components must specify the same base_image and target_image.'
            )
            raise sys.exit(1)

        self._target_image = target_images.pop()
        if self._target_image is None:
            logging.error(
                'Did not find a target_image specified in any of the'
                ' components. A target_image must be specified in order'
                ' to build the component.'
            )
            raise sys.exit(1)
        logging.info(f'Using target image: {self._target_image}')

        pip_index_urls = [
            url
            for comp in self._components
            for url in comp.pip_index_urls or []
        ]
        if pip_index_urls:
            self._pip_index_urls = list(dict.fromkeys(pip_index_urls))
            pip_trusted_hosts = []
            for comp in self._components:
                for index, host in enumerate(comp.pip_trusted_hosts or []):
                    if not _is_valid_trusted_host(host):
                        raise click.ClickException(
                            f'{comp.function_name}: pip_trusted_hosts[{index}] must be a hostname or '
                            'IPv6 address. Use brackets for an IPv6 address with a port. '
                            'Ports must be between 1 and 65535.'
                        )
                    pip_trusted_hosts.append(host)
            self._pip_trusted_hosts = list(dict.fromkeys(pip_trusted_hosts))

    def _maybe_write_file(
        self, filename: str, contents: str, overwrite: bool = False
    ):
        if filename in self._context_directory_files:
            logging.info(
                f'Found existing file {filename} under {self._context_directory}.'
            )
            if not overwrite:
                logging.info('Leaving this file untouched.')
                return
            else:
                logging.warning(f'Overwriting existing file {filename}')
        else:
            logging.warning(
                f'{filename} not found under {self._context_directory}. Creating one.'
            )

        filepath = self._context_directory / filename
        with open(filepath, 'w') as f:
            f.write(f'# Generated by KFP.\n{contents}')
        logging.info(f'Generated file {filepath}.')

    def generate_requirements_txt(self):
        dependencies = set()
        for component in self._components:
            for package in component.packages_to_install or []:
                dependencies.add(package)
        self._maybe_write_file(
            filename=_REQUIREMENTS_TXT,
            contents='\n'.join(sorted(dependencies)),
            overwrite=True,
        )

    def validate_dependency_urls(self):
        dependency_urls = list(self._pip_index_urls or [])
        for component in self._components:
            dependency_urls.extend(component.packages_to_install or [])
        if any(_has_unsafe_dependency_url(value) for value in dependency_urls):
            raise click.ClickException(
                'Component dependency URLs with embedded credentials, query '
                'parameters, or invalid syntax cannot be written to generated '
                'build files. Use credential-free URLs or a separately managed '
                'Docker build with secrets.'
            )

    def maybe_generate_dockerignore(self):
        self._maybe_write_file(_DOCKERIGNORE, _DOCKERIGNORE_TEMPLATE)

    def write_component_files(self):
        for component_info in self._components:
            filename = (
                component_info.output_component_file
                or f'{component_info.function_name}.yaml'
            )

            container_filename = (
                self._context_directory / _COMPONENT_METADATA_DIR / filename
            )
            container_filename.parent.mkdir(exist_ok=True, parents=True)
            component_info.component_spec.save_to_component_yaml(
                str(container_filename)
            )
            if component_info.output_component_file:
                component_info.component_spec.save_to_component_yaml(
                    component_info.output_component_file
                )

    def generate_kfp_config(self):
        config = kfp_config.KFPConfig(config_directory=self._context_directory)
        for component_info in self._components:
            relative_path = component_info.module_path.relative_to(
                self._context_directory
            )
            config.add_component(
                function_name=component_info.function_name, path=relative_path
            )
        config.save()

    def maybe_generate_dockerfile(self, overwrite_dockerfile: bool = False):
        index_urls_options = component_factory.make_index_url_options(
            self._pip_index_urls, self._pip_trusted_hosts
        )
        dockerfile_contents = _DOCKERFILE_TEMPLATE.format(
            base_image=self._base_image,
            maybe_copy_packages='\n'.join(
                filter(
                    None,
                    [
                        self._maybe_copy_kfp_package,
                        self._maybe_copy_additional_packages.rstrip(),
                    ],
                )
            ),
            component_root_dir=_COMPONENT_ROOT_DIR,
            package_paths=' '.join(
                [
                    *self._additional_package_paths,
                    str(self._kfp_package_path),
                ]
            ),
            requirements_file=_REQUIREMENTS_TXT,
            index_urls=index_urls_options,
        )

        self._maybe_write_file(
            _DOCKERFILE, dockerfile_contents, overwrite_dockerfile
        )

    def build_image(self, platform: str, push_image: bool):
        logging.info(f'Building image {self._target_image} using Docker...')
        client = docker.from_env()

        docker_log_prefix = 'Docker'

        try:
            context = str(self._context_directory)
            logs = client.api.build(
                path=context,
                dockerfile='Dockerfile',
                tag=self._target_image,
                decode=True,
                platform=platform,
            )
            for log in logs:
                message = log.get('stream', '').rstrip('\n')
                error = log.get('error', '').rstrip('\n')
                if message:
                    logging.info(f'{docker_log_prefix}: {message}')
                if error:
                    raise ComponentBuildError(
                        f'{docker_log_prefix} ERROR: {error}'
                    )

        except docker.errors.BuildError as e:
            for log in e.build_log:
                message = log.get('message', '').rstrip('\n')
                if message:
                    logging.error(f'{docker_log_prefix}: {message}')
            logging.error(f'{docker_log_prefix}: {e}')
            raise sys.exit(1)

        if not push_image:
            return

        logging.info(f'Pushing image {self._target_image}...')

        try:
            response = client.images.push(
                self._target_image, stream=True, decode=True
            )
            for log in response:
                status = log.get('status', '').rstrip('\n')
                error = log.get('error', '').rstrip('\n')
                layer = log.get('id', '')
                if status:
                    logging.info(f'{docker_log_prefix}: {layer} {status}')
                if error:
                    raise ComponentBuildError(
                        f'{docker_log_prefix} ERROR: {error}'
                    )
        except docker.errors.BuildError as e:
            logging.error(f'{docker_log_prefix}: {e}')
            raise e

        logging.info(
            f'Built and pushed component container {self._target_image}'
        )


@click.group(invoke_without_command=True)
@click.pass_context
def component(ctx: click.Context):
    """Builds shareable, containerized components."""
    if ctx.invoked_subcommand is None:
        click.echo(ctx.get_help())
        ctx.exit(0)


@component.command()
@click.argument(
    'components_directory', type=click.Path(exists=True, file_okay=False)
)
@click.option(
    '--component-filepattern',
    type=str,
    default='**/*.py',
    help='Filepattern to use when searching for KFP components. The'
    ' default searches all Python files in the specified directory.',
)
@click.option(
    '--engine',
    type=str,
    default='docker',
    help="[Deprecated] Engine to use to build the component's container.",
    hidden=True,
)
@click.option(
    '--kfp-package-path',
    type=click.Path(exists=True),
    default=None,
    help='A pip-installable path to the KFP package.',
)
@click.option(
    '--additional-package-path',
    'additional_package_paths',
    type=click.Path(exists=True),
    multiple=True,
    help='An additional local pip-installable path to include in the image.',
)
@click.option(
    '--overwrite-dockerfile',
    type=bool,
    is_flag=True,
    default=False,
    help='Set this to true to always generate a Dockerfile'
    ' as part of the build process',
)
@click.option(
    '--build-image/--no-build-image',
    type=bool,
    is_flag=True,
    default=True,
    help='Build the container image.',
)
@click.option(
    '--platform',
    type=str,
    default='linux/amd64',
    help='The platform to build the container image for.',
)
@click.option(
    '--push-image/--no-push-image',
    type=bool,
    is_flag=True,
    default=True,
    help='Push the built image to its remote repository.',
)
def build(
    components_directory: str,
    component_filepattern: str,
    engine: str,
    kfp_package_path: Optional[str],
    additional_package_paths: Sequence[str],
    overwrite_dockerfile: bool,
    build_image: bool,
    platform: str,
    push_image: bool,
):
    """Builds containers for KFP v2 Python-based components."""

    if build_image and engine != 'docker':
        warnings.warn(
            'The --engine option is deprecated and does not need to be passed. Only Docker engine is supported and will be used by default.',
            DeprecationWarning,
            stacklevel=2,
        )
        sys.exit(1)

    components_directory = pathlib.Path(components_directory)
    components_directory = components_directory.resolve()

    if not components_directory.is_dir():
        logging.error(
            f'{components_directory} does not seem to be a valid directory.'
        )
        raise sys.exit(1)

    if build_image and not _DOCKER_IS_PRESENT:
        logging.error(
            'The `docker` Python package was not found in the current'
            ' environment. Please run `pip install docker` to install it.'
            ' Optionally, you can also  install KFP with all of its'
            ' optional dependencies by running `pip install kfp[all]`.'
            ' Alternatively, you can skip the container image build using'
            ' the --no-build-image flag.'
        )
        raise sys.exit(1)

    if kfp_package_path is not None and _has_unsafe_dependency_url(
        kfp_package_path
    ):
        raise click.ClickException(
            'KFP package paths with embedded credentials or query parameters '
            'cannot be written to generated build files. Use a credential-free '
            'URL or a separately managed Docker build with secrets.'
        )

    kfp_package_path = (
        pathlib.Path(kfp_package_path) if kfp_package_path is not None else None
    )
    builder = ComponentBuilder(
        context_directory=components_directory,
        kfp_package_path=kfp_package_path,
        additional_package_paths=[
            pathlib.Path(path) for path in additional_package_paths
        ],
        component_filepattern=component_filepattern,
    )
    builder.write_component_files()
    builder.generate_kfp_config()

    builder.generate_requirements_txt()
    builder.maybe_generate_dockerignore()
    builder.maybe_generate_dockerfile(overwrite_dockerfile=overwrite_dockerfile)
    if build_image:
        builder.build_image(platform=platform, push_image=push_image)
