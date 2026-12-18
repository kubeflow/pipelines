from typing import List

from kfp import compiler, dsl
from kfp.dsl import Input, Model, Output


@dsl.component
def make(j: int, model: Output[Model]):
    with open(model.path, 'w') as f:
        f.write(str(j))


@dsl.pipeline
def branch(j: int) -> Model:
    with dsl.If(j > 1):
        a = make(j=j)
    with dsl.Else():
        b = make(j=j)
    return dsl.OneOf(a.outputs['model'], b.outputs['model'])


@dsl.component
def summarize(models: Input[List[Model]]):
    print('MODELS', len(models))


@dsl.pipeline
def collected_oneof_cached_loop(items: List[int] = [2, 2]):
    # With the default items, both iterations take the same branch with the
    # same input, so the second one reuses the output of the first from the
    # cache.
    with dsl.ParallelFor(items, parallelism=1) as j:
        br = branch(j=j)
    summarize(models=dsl.Collected(br.output)).set_caching_options(False)


if __name__ == '__main__':
    compiler.Compiler().compile(
        collected_oneof_cached_loop,
        package_path=__file__.replace('.py', '.yaml'),
    )
