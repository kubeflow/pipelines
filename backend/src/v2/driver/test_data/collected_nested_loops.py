from typing import List, NamedTuple

from kfp import compiler, dsl
from kfp.dsl import Input, Metrics, Model, Output


@dsl.component
def score(i: int, j: int, model: Output[Model], metrics: Output[Metrics]):
    with open(model.path, 'w') as f:
        f.write(f'{i}-{j}')
    metrics.log_metric('accuracy', 10 * i + j)
    metrics.log_metric('loss', 100 - (10 * i + j))


@dsl.component
def summarize(models: Input[List[Model]], metrics: Input[List[Metrics]]):
    for model, m in zip(models, metrics):
        print(model.uri, m.metadata)


@dsl.component
def inspect_model(model: Input[Model]):
    print(model.uri)


@dsl.component
def inspect_metrics(metrics: Input[Metrics]):
    print(metrics.metadata)


@dsl.pipeline
def summarize_nested(models: Input[List[Model]], metrics: Input[List[Metrics]]):
    summarize(models=models, metrics=metrics)


@dsl.pipeline
def iterate_collections(
    models: Input[List[Model]], metrics: Input[List[Metrics]]
):
    with dsl.ParallelFor(models) as model:
        inspect_model(model=model)
    with dsl.ParallelFor(metrics) as m:
        inspect_metrics(metrics=m)


GridOutputs = NamedTuple(
    'GridOutputs', [('models', List[Model]), ('metrics', List[Metrics])]
)


@dsl.pipeline
def score_grid() -> GridOutputs:
    with dsl.ParallelFor([0, 1]) as i:
        with dsl.ParallelFor([0, 1]) as j:
            scored = score(i=i, j=j).set_caching_options(False)
    return GridOutputs(
        models=dsl.Collected(scored.outputs['model']),
        metrics=dsl.Collected(scored.outputs['metrics']),
    )


@dsl.pipeline
def collected_nested_loops():
    with dsl.ParallelFor([0, 1]) as i:
        with dsl.ParallelFor([0, 1]) as j:
            scored = score(i=i, j=j).set_caching_options(False)
    summarize(
        models=dsl.Collected(scored.outputs['model']),
        metrics=dsl.Collected(scored.outputs['metrics']),
    )
    summarize_nested(
        models=dsl.Collected(scored.outputs['model']),
        metrics=dsl.Collected(scored.outputs['metrics']),
    )
    iterate_collections(
        models=dsl.Collected(scored.outputs['model']),
        metrics=dsl.Collected(scored.outputs['metrics']),
    )
    grid = score_grid()
    summarize(models=grid.outputs['models'], metrics=grid.outputs['metrics'])

    with dsl.ParallelFor([0, 1]) as a:
        with dsl.ParallelFor([0, 1]) as b:
            with dsl.ParallelFor([0, 1]) as c:
                deep = score(i=b, j=c).set_caching_options(False)
    summarize(
        models=dsl.Collected(deep.outputs['model']),
        metrics=dsl.Collected(deep.outputs['metrics']),
    )


if __name__ == '__main__':
    compiler.Compiler().compile(
        collected_nested_loops,
        package_path=__file__.replace('.py', '.yaml'),
    )
