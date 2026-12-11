from typing import List

from kfp import compiler, dsl
from kfp.dsl import Input, Model


@dsl.component
def consume(model: Input[Model], models: Input[List[Model]]):
    print(model.path, [m.path for m in models])


@dsl.component
def use_paths(paths: List[str], constants: List[str], config: dict):
    print(paths, constants, config)


@dsl.pipeline
def consume_imported(model: Input[Model]):
    consume(model=model, models=[model, model])


@dsl.pipeline(
    pipeline_config=dsl.PipelineConfig(
        workspace=dsl.WorkspaceConfig(size='1Gi')
    )
)
def workspace_artifact_nested(name: str = 'data'):
    imported = dsl.importer(
        artifact_uri='s3://bucket/model',
        artifact_class=Model,
        download_to_workspace=True,
    )
    consume_imported(model=imported.output)
    use_paths(
        paths=[name, dsl.WORKSPACE_PATH_PLACEHOLDER + '/model'],
        constants=[dsl.WORKSPACE_PATH_PLACEHOLDER + '/a'],
        config={'out': [dsl.WORKSPACE_PATH_PLACEHOLDER + '/b']},
    )


if __name__ == '__main__':
    compiler.Compiler().compile(
        workspace_artifact_nested,
        package_path=__file__.replace('.py', '.yaml'),
    )
