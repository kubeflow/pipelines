from typing import List

from kfp import compiler, dsl
from kfp.dsl import Input, Model, Output


@dsl.component
def make(i: int, j: int, model: Output[Model]):
    with open(model.path, 'w') as f:
        f.write(f'{i}-{j}')


@dsl.pipeline
def branch(i: int, j: int) -> Model:
    with dsl.If(j > 1):
        a = make(i=i, j=j)
    with dsl.Else():
        b = make(i=i, j=j)
    return dsl.OneOf(a.outputs['model'], b.outputs['model'])


@dsl.component
def summarize(models: Input[List[Model]]):
    print('MODELS', len(models))


@dsl.pipeline
def collected_oneof_nested_loops(
    outer: List[int] = [0, 1], inner: List[int] = [0, 2]
):
    # The inner iterations take different branches, and the collection must
    # keep the same order as other nested-loop collections.
    with dsl.ParallelFor(outer, parallelism=1) as i:
        with dsl.ParallelFor(inner, parallelism=1) as j:
            br = branch(i=i, j=j)
    summarize(models=dsl.Collected(br.output)).set_caching_options(False)


if __name__ == '__main__':
    compiler.Compiler().compile(
        collected_oneof_nested_loops,
        package_path=__file__.replace('.py', '.yaml'),
    )
