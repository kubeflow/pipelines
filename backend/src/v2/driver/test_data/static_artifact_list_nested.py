from typing import List

from kfp import compiler, dsl
from kfp.dsl import Input, Model, Output


@dsl.component
def train(name: str, model: Output[Model]):
    with open(model.path, 'w') as f:
        f.write(name)


@dsl.component
def evaluate(models: Input[List[Model]]):
    for model in models:
        print(model.uri)


@dsl.pipeline
def evaluate_models(models: Input[List[Model]]):
    evaluate(models=models)


@dsl.pipeline
def static_artifact_list_nested():
    first = train(name='a')
    second = train(name='b')
    evaluate_models(models=[first.output, second.output, first.output])


if __name__ == '__main__':
    compiler.Compiler().compile(
        static_artifact_list_nested,
        package_path=__file__.replace('.py', '.yaml'),
    )
