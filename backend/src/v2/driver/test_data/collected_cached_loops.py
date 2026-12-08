from typing import List, NamedTuple

from kfp import compiler, dsl
from kfp.dsl import Input, Metrics, Model, Output


@dsl.component
def score(j: int, model: Output[Model], metrics: Output[Metrics]):
    with open(model.path, 'w') as f:
        f.write(str(j))
    metrics.log_metric('accuracy', j)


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


ScoreOutputs = NamedTuple(
    'ScoreOutputs', [('model', Model), ('metrics', Metrics)]
)


@dsl.pipeline
def score_once(j: int) -> ScoreOutputs:
    scored = score(j=j)
    return ScoreOutputs(
        model=scored.outputs['model'], metrics=scored.outputs['metrics']
    )


@dsl.pipeline
def collected_cached_loops():
    # score ignores the outer item, so every outer iteration after the first
    # reuses the outputs of the first from the cache.
    with dsl.ParallelFor([0, 1]) as i:
        with dsl.ParallelFor([0, 1]) as j:
            scored = score(j=j)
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

    with dsl.ParallelFor([2, 2]) as k:
        once = score_once(j=k)
    summarize(
        models=dsl.Collected(once.outputs['model']),
        metrics=dsl.Collected(once.outputs['metrics']),
    )


if __name__ == '__main__':
    compiler.Compiler().compile(
        collected_cached_loops,
        package_path=__file__.replace('.py', '.yaml'),
    )
