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
"""KFP v2 image processing, visual feature extraction, and anomaly detection 
pipeline."""

from kfp import compiler, dsl


@dsl.component(
    base_image='python:3.11',
    packages_to_install=['numpy>=1.24.0', 'Pillow>=10.0.0'],
)
def fetch_image_batch(
    staging_dir: dsl.Output[dsl.Dataset],
    source_uri: str = 's3://vision-datasets/batches/batch_001.tar.gz',
    num_images: int = 24,
    seed: int = 42,
) -> None:
    """Simulate pulling a compressed batch of images and unpacking to staging.

    Args:
        staging_dir: Output directory artifact containing unpacked raw images.
        source_uri: Simulated object-store URI of the compressed image batch.
        num_images: Number of images in the simulated batch.
        seed: Random seed for reproducible synthetic image generation.
    """
    import io
    import json
    import tarfile
    from pathlib import Path

    import numpy as np
    from PIL import Image

    staging_path = Path(staging_dir.path)
    staging_path.mkdir(parents=True, exist_ok=True)

    rng = np.random.default_rng(seed)

    # Simulate pulling a compressed tar.gz archive of image arrays from an object store.
    archive_buffer = io.BytesIO()
    with tarfile.open(fileobj=archive_buffer, mode='w:gz') as tar:
        for idx in range(num_images):
            height = int(rng.integers(128, 320))
            width = int(rng.integers(128, 320))

            if idx >= max(1, int(num_images * 0.9)):
                pixels = rng.integers(
                    0, 256, size=(height, width, 3), dtype=np.uint8
                )
            else:
                base = rng.normal(
                    loc=128.0, scale=18.0, size=(height, width, 3)
                )
                pixels = np.clip(base, 0, 255).astype(np.uint8)

            img_bytes = io.BytesIO()
            Image.fromarray(pixels, mode='RGB').save(img_bytes, format='PNG')
            raw_bytes = img_bytes.getvalue()

            tar_info = tarfile.TarInfo(name=f'image_{idx:04d}.png')
            tar_info.size = len(raw_bytes)
            tar.addfile(tar_info, io.BytesIO(raw_bytes))

    archive_buffer.seek(0)

    # Unpack compressed archive safely into the target staging directory.
    extracted_files = []
    with tarfile.open(fileobj=archive_buffer, mode='r:gz') as tar:
        for member in tar.getmembers():
            if not member.isfile():
                continue
            filename = Path(member.name).name
            if not filename:
                continue
            member_file = tar.extractfile(member)
            if member_file is None:
                continue
            (staging_path / filename).write_bytes(member_file.read())
            extracted_files.append(filename)

    manifest = {
        'source_uri': source_uri,
        'num_images': len(extracted_files),
        'files': sorted(extracted_files),
    }
    (staging_path / 'manifest.json').write_text(
        json.dumps(manifest, indent=2), encoding='utf-8'
    )

    staging_dir.metadata['source_uri'] = source_uri
    staging_dir.metadata['num_images'] = len(extracted_files)
    print(
        f'Unpacked {len(extracted_files)} images from {source_uri} to {staging_path}'
    )


@dsl.component(
    base_image='python:3.11',
    packages_to_install=['numpy>=1.24.0', 'Pillow>=10.0.0'],
)
def extract_visual_features(
    raw_images_dir: dsl.Input[dsl.Dataset],
    features_dir: dsl.Output[dsl.Dataset],
    target_width: int = 224,
    target_height: int = 224,
) -> None:
    """Resize raw images, flatten into structural feature matrices, and save to 
    directory.

    Args:
        raw_images_dir: Input directory artifact containing staged raw images.
        features_dir: Output directory artifact storing flattened feature matrices.
        target_width: Target resize width in pixels.
        target_height: Target resize height in pixels.
    """
    import json
    from pathlib import Path

    import numpy as np
    from PIL import Image

    input_path = Path(raw_images_dir.path)
    output_path = Path(features_dir.path)
    output_path.mkdir(parents=True, exist_ok=True)

    image_extensions = {'.png', '.jpg', '.jpeg', '.bmp'}
    image_paths = sorted(
        p
        for p in input_path.iterdir()
        if p.is_file() and p.suffix.lower() in image_extensions
    )
    if not image_paths:
        raise ValueError(f'No image files found in {input_path}')

    flattened_vectors = []
    processed_names = []
    for img_path in image_paths:
        with Image.open(img_path) as img:
            resized = img.convert('RGB').resize(
                (target_width, target_height), Image.Resampling.BILINEAR
            )
            arr = np.asarray(resized, dtype=np.float32) / 255.0
            flattened_vectors.append(arr.reshape(-1))
            processed_names.append(img_path.name)

    feature_matrix = np.vstack(flattened_vectors)
    np.save(output_path / 'feature_matrix.npy', feature_matrix)

    metadata = {
        'num_samples': int(feature_matrix.shape[0]),
        'feature_dim': int(feature_matrix.shape[1]),
        'target_size': [target_width, target_height],
        'image_files': processed_names,
    }
    (output_path / 'metadata.json').write_text(
        json.dumps(metadata, indent=2), encoding='utf-8'
    )

    features_dir.metadata['num_samples'] = int(feature_matrix.shape[0])
    features_dir.metadata['feature_dim'] = int(feature_matrix.shape[1])
    print(f'Extracted feature matrix {feature_matrix.shape} into {output_path}')


@dsl.component(
    base_image='python:3.11',
    packages_to_install=[
        'numpy>=1.24.0',
        'scikit-learn>=1.3.0',
        'joblib>=1.3.0',
    ],
)
def train_anomaly_detector(
    features_dir: dsl.Input[dsl.Dataset],
    model: dsl.Output[dsl.Model],
    metrics: dsl.Output[dsl.Metrics],
    contamination: float = 0.1,
    n_estimators: int = 100,
    random_state: int = 42,
) -> float:
    """Fit an Isolation Forest on extracted features and log execution time and 
    anomaly score.

    Args:
        features_dir: Input directory artifact containing feature_matrix.npy.
        model: Output serialized Isolation Forest model artifact.
        metrics: Output KFP Metrics artifact recording execution time and scores.
        contamination: Expected proportion of anomalies in the batch.
        n_estimators: Number of base estimators in the Isolation Forest.
        random_state: Random seed for deterministic model fitting.

    Returns:
        Mean decision-function anomaly score across the image batch.
    """
    import time
    from pathlib import Path

    import joblib
    import numpy as np
    from sklearn.ensemble import IsolationForest

    start_time = time.perf_counter()

    features_path = Path(features_dir.path) / 'feature_matrix.npy'
    feature_matrix = np.load(features_path)

    detector = IsolationForest(
        n_estimators=n_estimators,
        contamination=contamination,
        random_state=random_state,
    )
    predictions = detector.fit_predict(feature_matrix)
    decision_scores = detector.decision_function(feature_matrix)

    final_anomaly_score = float(np.mean(decision_scores))
    num_anomalies = int(np.sum(predictions == -1))
    total_execution_time = float(time.perf_counter() - start_time)

    model_dir = Path(model.path)
    model_dir.mkdir(parents=True, exist_ok=True)
    joblib.dump(detector, model_dir / 'isolation_forest.joblib')
    model.metadata['framework'] = 'scikit-learn'
    model.metadata['algorithm'] = 'IsolationForest'
    model.metadata['num_samples'] = int(feature_matrix.shape[0])

    metrics.log_metric(
        'total_execution_time_seconds', round(total_execution_time, 6)
    )
    metrics.log_metric('final_anomaly_score', round(final_anomaly_score, 6))
    metrics.log_metric('num_anomalies_detected', num_anomalies)
    metrics.log_metric('num_samples', int(feature_matrix.shape[0]))

    print(
        f'Training completed in {total_execution_time:.4f}s | '
        f'final_anomaly_score={final_anomaly_score:.6f} | '
        f'anomalies_detected={num_anomalies}/{feature_matrix.shape[0]}'
    )
    return final_anomaly_score


@dsl.pipeline(
    name='image-anomaly-detection-pipeline',
    description=(
        'Sequential KFP v2 image batch fetching, visual feature extraction, '
        'and Isolation Forest anomaly detection pipeline.'
    ),
)
def image_anomaly_detection_pipeline(
    source_uri: str = 's3://vision-datasets/batches/batch_001.tar.gz',
    num_images: int = 24,
    target_width: int = 224,
    target_height: int = 224,
    contamination: float = 0.1,
    n_estimators: int = 100,
    random_state: int = 42,
):
    """Run sequential image batch fetch, feature extraction, and 
    anomaly training."""
    fetch_task = fetch_image_batch(
        source_uri=source_uri,
        num_images=num_images,
        seed=random_state,
    )
    extract_task = extract_visual_features(
        raw_images_dir=fetch_task.outputs['staging_dir'],
        target_width=target_width,
        target_height=target_height,
    )
    train_anomaly_detector(
        features_dir=extract_task.outputs['features_dir'],
        contamination=contamination,
        n_estimators=n_estimators,
        random_state=random_state,
    )


if __name__ == '__main__':
    compiler.Compiler().compile(
        pipeline_func=image_anomaly_detection_pipeline,
        package_path=__file__ + '.yaml',
    )
