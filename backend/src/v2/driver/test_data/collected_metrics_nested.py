from typing import List

from kfp import compiler, dsl
from kfp.dsl import Input, Metrics, Output


@dsl.component
def score(x: int, metrics: Output[Metrics]):
    metrics.log_metric('accuracy', x / 10)
    metrics.log_metric('loss', 1 - x / 10)


@dsl.component
def summarize(metrics: Input[List[Metrics]]):
    for m in metrics:
        print(m.metadata)


@dsl.pipeline
def summarize_nested(metrics: Input[List[Metrics]]):
    summarize(metrics=metrics)


@dsl.pipeline
def collected_metrics_nested():
    with dsl.ParallelFor([7, 8, 9]) as x:
        scored = score(x=x)
    summarize(metrics=dsl.Collected(scored.outputs['metrics']))
    summarize_nested(metrics=dsl.Collected(scored.outputs['metrics']))


if __name__ == '__main__':
    compiler.Compiler().compile(
        collected_metrics_nested,
        package_path=__file__.replace('.py', '.yaml'),
    )
