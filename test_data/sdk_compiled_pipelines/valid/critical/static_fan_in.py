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
"""Static fan-in of task outputs with Python lists (#11930).

Models trained by independent tasks are evaluated together, and their
scores are compared as typed values. Each consumer checks the order,
repeats and types it receives, so the run fails if any are wrong.
"""

from typing import List

from kfp import compiler, dsl
from kfp.dsl import Input, Model, Output


@dsl.component
def train(name: str, model: Output[Model]) -> float:
    with open(model.path, 'w') as f:
        f.write(name)
    model.metadata['name'] = name
    return {'svc': 0.81, 'xgb': 0.86, 'lr': 0.79}[name]


@dsl.component
def evaluate_models(models: Input[List[Model]]) -> str:
    names = []
    for model in models:
        with open(model.path) as f:
            names.append(f.read())
    assert names == ['svc', 'xgb', 'lr', 'svc'], names
    assert [model.metadata['name'] for model in models] == names
    return names[1]


@dsl.component
def compare_scores(scores: List[float], threshold: float) -> str:
    assert scores == [0.81, 0.86, 0.79, 0.8], scores
    assert all(isinstance(score, float) for score in scores), scores
    best = max(range(3), key=lambda index: scores[index])
    assert scores[best] > threshold
    return ['svc', 'xgb', 'lr'][best]


@dsl.component
def check_selection(best_by_model: str, best_by_score: str):
    assert best_by_model == best_by_score == 'xgb', (
        best_by_model,
        best_by_score,
    )


@dsl.pipeline
def evaluate_together(
    models: Input[List[Model]],
    scores: List[float],
    threshold: float,
) -> str:
    by_model = evaluate_models(models=models)
    by_score = compare_scores(scores=scores, threshold=threshold)
    check_selection(
        best_by_model=by_model.output, best_by_score=by_score.output
    )
    return by_score.output


@dsl.pipeline(name='static-fan-in')
def static_fan_in(threshold: float = 0.8):
    svc = train(name='svc')
    xgb = train(name='xgb')
    lr = train(name='lr')

    evaluate_together(
        models=[
            svc.outputs['model'],
            xgb.outputs['model'],
            lr.outputs['model'],
            svc.outputs['model'],
        ],
        scores=[
            svc.outputs['Output'],
            xgb.outputs['Output'],
            lr.outputs['Output'],
            0.8,
        ],
        threshold=threshold,
    )


if __name__ == '__main__':
    compiler.Compiler().compile(
        pipeline_func=static_fan_in,
        package_path=__file__.replace('.py', '.yaml'),
    )
