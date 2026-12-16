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

from kfp import compiler
from kfp import dsl
from kfp import kubernetes


@dsl.container_component
def produce(output: dsl.Output[dsl.Dataset]) -> dsl.ContainerSpec:
    return dsl.ContainerSpec(
        image='alpine:3.23',
        command=['sh', '-ec'],
        args=[
            'mkdir -p "$(dirname "$0")"; printf "%s" "${POD_UID:?}" > "$0"',
            output.path,
        ],
    )


@dsl.container_component
def check_readiness() -> dsl.ContainerSpec:
    return dsl.ContainerSpec(
        image='alpine:3.23',
        command=['sh', '-c'],
        args=['echo "readiness=$READINESS"; test "$READINESS" = ready'],
    )


@dsl.container_component
def consume(dataset: dsl.Input[dsl.Dataset]) -> dsl.ContainerSpec:
    return dsl.ContainerSpec(
        image='alpine:3.23',
        command=['sh', '-ec'],
        args=['uid=$(cat "$0"); echo "consumed=$uid"', dataset.path],
    )


@dsl.pipeline
def nested_tasks(config_map_name: str) -> None:
    producer = produce().set_caching_options(False)
    kubernetes.use_field_path_as_env(producer, 'POD_UID', 'metadata.uid')
    kubernetes.add_pod_label(producer, 'kfp-retry-stage', 'producer')

    task = check_readiness().after(producer).set_caching_options(False)
    kubernetes.add_pod_label(task, 'kfp-retry-stage', 'readiness')
    kubernetes.use_config_map_as_env(
        task,
        config_map_name=config_map_name,
        config_map_key_to_env={'readiness': 'READINESS'},
    )

    consumer = consume(dataset=producer.output).after(task)
    consumer.set_caching_options(False)
    kubernetes.add_pod_label(consumer, 'kfp-retry-stage', 'consumer')


@dsl.pipeline(name='argo-compatibility-retry')
def retry_run(config_map_name: str) -> None:
    # Fail the exit task too, so the retry must recover both the DAG and its hook.
    cleanup = check_readiness().set_caching_options(False)
    kubernetes.add_pod_label(cleanup, 'kfp-retry-stage', 'cleanup')
    kubernetes.use_config_map_as_env(
        cleanup,
        config_map_name=config_map_name,
        config_map_key_to_env={'readiness': 'READINESS'},
    )
    with dsl.ExitHandler(cleanup):
        nested_tasks(config_map_name=config_map_name).set_caching_options(False)


if __name__ == '__main__':
    compiler.Compiler().compile(
        pipeline_func=retry_run,
        package_path=__file__.replace('.py', '.yaml'),
    )
