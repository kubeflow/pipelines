from typing import List

from kfp import compiler, dsl
from kfp.dsl import Input, Model, Output


@dsl.component
def make(i: int, j: int, model: Output[Model]):
    with open(model.path, 'w') as f:
        f.write(f'{i}-{j}')


@dsl.pipeline
def make_once(i: int, j: int) -> Model:
    return make(i=i, j=j).outputs['model']


@dsl.component
def summarize(models: Input[List[Model]]):
    print('MODELS', len(models))


@dsl.pipeline
def collected_nested_pipeline_loops():
    # make runs inside a nested pipeline, so its output records no loop
    # iteration of its own.
    with dsl.ParallelFor([0, 1]) as i:
        with dsl.ParallelFor([0, 1]) as j:
            made = make_once(i=i, j=j)
    summarize(models=dsl.Collected(made.output)).set_caching_options(False)


if __name__ == '__main__':
    compiler.Compiler().compile(
        collected_nested_pipeline_loops,
        package_path=__file__.replace('.py', '.yaml'),
    )
