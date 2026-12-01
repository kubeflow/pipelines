"""KFP v2 pipeline for image batch ingestion, visual feature extraction, and 
anomaly detection."""

import os
import sys

from kfp import compiler, dsl
from kfp.dsl import Dataset, Input, Metrics, Model, Output


@dsl.component(
    base_image='python:3.11-slim',
    packages_to_install=['numpy>=1.24,<3', 'pillow>=10.0'],
)
def fetch_image_batch(
    staging_dir: Output[Dataset],
    source_uri: str = 's3://vision-datasets/batches/batch_001.tar.gz',
    num_images: int = 24,
    raw_width: int = 256,
    raw_height: int = 256,
    anomaly_fraction: float = 0.15,
    seed: int = 42,
) -> None:
    """Simulate pulling a compressed image batch from an object store and 
    unpacking it.

    Creates a simulated gzipped tar archive of synthetic RGB images (mostly normal
    smooth gradients with a subset containing structural anomalies), then unpacks
    the archive into ``staging_dir.path``.
    """
    import io
    import json
    import logging
    import os
    import tarfile

    import numpy as np
    from PIL import Image

    logging.basicConfig(
        level=logging.INFO, format='%(asctime)s %(levelname)s %(message)s'
    )
    logger = logging.getLogger(__name__)

    if num_images <= 0:
        raise ValueError(f'num_images must be positive, got {num_images}')
    if not 0.0 <= anomaly_fraction < 1.0:
        raise ValueError(
            f'anomaly_fraction must be in [0.0, 1.0), got {anomaly_fraction}'
        )

    rng = np.random.default_rng(seed)
    os.makedirs(staging_dir.path, exist_ok=True)

    # Simulate downloading a compressed batch archive from an object store into memory.
    archive_buffer = io.BytesIO()
    num_anomalies = (
        max(1, int(round(num_images * anomaly_fraction)))
        if anomaly_fraction > 0
        else 0
    )
    anomaly_indices = set(
        rng.choice(
            num_images, size=min(num_anomalies, num_images), replace=False
        ).tolist()
    )

    x_grad = np.linspace(0, 255, raw_width, dtype=np.float32)
    y_grad = np.linspace(0, 255, raw_height, dtype=np.float32)
    base_xx, base_yy = np.meshgrid(x_grad, y_grad)

    manifest = []
    with tarfile.open(fileobj=archive_buffer, mode='w:gz') as tar:
        for idx in range(num_images):
            is_anomaly = idx in anomaly_indices
            if is_anomaly:
                # Structural anomaly: high-frequency noise and stark block artifacts.
                arr = rng.integers(
                    0, 256, size=(raw_height, raw_width, 3), dtype=np.uint8
                )
                arr[
                    raw_height // 4 : raw_height // 2,
                    raw_width // 4 : raw_width // 2,
                ] = 255
            else:
                # Normal image: smooth correlated spatial pattern with mild sensor noise.
                r = np.clip(
                    base_xx + rng.normal(0, 4.0, size=(raw_height, raw_width)),
                    0,
                    255,
                )
                g = np.clip(
                    base_yy + rng.normal(0, 4.0, size=(raw_height, raw_width)),
                    0,
                    255,
                )
                b = np.clip(
                    0.5 * (base_xx + base_yy)
                    + rng.normal(0, 4.0, size=(raw_height, raw_width)),
                    0,
                    255,
                )
                arr = np.stack([r, g, b], axis=-1).astype(np.uint8)

            img = Image.fromarray(arr, mode='RGB')
            img_bytes = io.BytesIO()
            img.save(img_bytes, format='PNG')
            raw_bytes = img_bytes.getvalue()

            filename = f'img_{idx:04d}.png'
            info = tarfile.TarInfo(name=filename)
            info.size = len(raw_bytes)
            tar.addfile(info, io.BytesIO(raw_bytes))
            manifest.append(
                {'filename': filename, 'simulated_anomaly': is_anomaly}
            )

    archive_bytes = archive_buffer.getvalue()
    logger.info(
        'Pulled compressed batch from %s (%d bytes, %d images); unpacking to %s',
        source_uri,
        len(archive_bytes),
        num_images,
        staging_dir.path,
    )

    # Unpack the compressed batch into the target staging directory.
    archive_buffer.seek(0)
    with tarfile.open(fileobj=archive_buffer, mode='r:gz') as tar:
        if hasattr(tarfile, 'data_filter'):
            tar.extractall(path=staging_dir.path, filter='data')
        else:
            tar.extractall(path=staging_dir.path)

    manifest_path = os.path.join(staging_dir.path, 'manifest.json')
    with open(manifest_path, 'w', encoding='utf-8') as f:
        json.dump({'source_uri': source_uri, 'images': manifest}, f, indent=2)

    staging_dir.metadata['source_uri'] = source_uri
    staging_dir.metadata['num_images'] = num_images
    staging_dir.metadata['staging_path'] = staging_dir.path
    logger.info(
        'Unpacked %d images into staging path: %s', num_images, staging_dir.path
    )


@dsl.component(
    base_image='python:3.11-slim',
    packages_to_install=['numpy>=1.24,<3', 'pillow>=10.0'],
)
def extract_visual_features(
    staging_dir: Input[Dataset],
    features_dir: Output[Dataset],
    target_width: int = 224,
    target_height: int = 224,
    grayscale: bool = False,
) -> None:
    """Resize staged images, flatten arrays into structural feature matrices, 
    and save to directory."""
    import json
    import logging
    import os

    import numpy as np
    from PIL import Image

    logging.basicConfig(
        level=logging.INFO, format='%(asctime)s %(levelname)s %(message)s'
    )
    logger = logging.getLogger(__name__)

    supported_exts = ('.png', '.jpg', '.jpeg', '.bmp', '.tiff')
    image_files = sorted(
        fname
        for fname in os.listdir(staging_dir.path)
        if fname.lower().endswith(supported_exts)
    )
    if not image_files:
        raise FileNotFoundError(
            f'No supported image files found in {staging_dir.path}'
        )

    os.makedirs(features_dir.path, exist_ok=True)
    color_mode = 'L' if grayscale else 'RGB'
    resampling = getattr(Image, 'Resampling', Image).BILINEAR

    feature_vectors = []
    processed_records = []

    for fname in image_files:
        img_path = os.path.join(staging_dir.path, fname)
        with Image.open(img_path) as img:
            converted = img.convert(color_mode)
            resized = converted.resize(
                (target_width, target_height), resample=resampling
            )
            normalized = np.asarray(resized, dtype=np.float32) / 255.0
            flattened = normalized.reshape(-1)
            feature_vectors.append(flattened)
            processed_records.append(
                {
                    'filename': fname,
                    'source_path': img_path,
                    'feature_dim': int(flattened.shape[0]),
                }
            )

    feature_matrix = np.vstack(feature_vectors).astype(np.float32)
    matrix_path = os.path.join(features_dir.path, 'feature_matrix.npy')
    np.save(matrix_path, feature_matrix)

    # Preserve manifest labels if present from staging for downstream evaluation/auditing.
    staging_manifest_path = os.path.join(staging_dir.path, 'manifest.json')
    staging_manifest = {}
    if os.path.exists(staging_manifest_path):
        with open(staging_manifest_path, 'r', encoding='utf-8') as f:
            staging_manifest = json.load(f)

    index_path = os.path.join(features_dir.path, 'features_index.json')
    with open(index_path, 'w', encoding='utf-8') as f:
        json.dump(
            {
                'target_width': target_width,
                'target_height': target_height,
                'color_mode': color_mode,
                'matrix_file': 'feature_matrix.npy',
                'matrix_shape': list(feature_matrix.shape),
                'records': processed_records,
                'staging_manifest': staging_manifest,
            },
            f,
            indent=2,
        )

    features_dir.metadata['output_dir'] = features_dir.path
    features_dir.metadata['num_samples'] = int(feature_matrix.shape[0])
    features_dir.metadata['feature_dim'] = int(feature_matrix.shape[1])
    features_dir.metadata['target_dimensions'] = (
        f'{target_width}x{target_height}'
    )

    logger.info(
        'Extracted feature matrix of shape %s to directory: %s',
        feature_matrix.shape,
        features_dir.path,
    )


@dsl.component(
    base_image='python:3.11-slim',
    packages_to_install=['numpy>=1.24,<3', 'scikit-learn>=1.3'],
)
def train_anomaly_detector(
    features_dir: Input[Dataset],
    model_artifact: Output[Model],
    metrics: Output[Metrics],
    contamination: float = 0.15,
    n_estimators: int = 100,
    random_state: int = 42,
) -> None:
    """Fit an Isolation Forest on extracted visual features and log execution 
    time and anomaly score."""
    import json
    import logging
    import os
    import pickle
    import time

    import numpy as np
    from sklearn.ensemble import IsolationForest

    logging.basicConfig(
        level=logging.INFO, format='%(asctime)s %(levelname)s %(message)s'
    )
    logger = logging.getLogger(__name__)

    start_time = time.perf_counter()

    matrix_path = os.path.join(features_dir.path, 'feature_matrix.npy')
    if not os.path.exists(matrix_path):
        raise FileNotFoundError(f'Expected feature matrix at {matrix_path}')

    feature_matrix = np.load(matrix_path)
    if feature_matrix.ndim != 2 or feature_matrix.shape[0] == 0:
        raise ValueError(
            f'Invalid feature matrix shape: {feature_matrix.shape}'
        )

    if not 0.0 <= contamination <= 0.5:
        raise ValueError(
            f'contamination must be in [0.0, 0.5], got {contamination}'
        )

    detector = IsolationForest(
        n_estimators=n_estimators,
        contamination=contamination if contamination > 0.0 else 'auto',
        random_state=random_state,
    )
    predictions = detector.fit_predict(feature_matrix)
    # Higher values of -score_samples indicate stronger structural anomaly likelihood.
    raw_scores = detector.score_samples(feature_matrix)
    anomaly_scores = -raw_scores
    final_anomaly_score = float(np.mean(anomaly_scores))

    anomalous_indices = np.where(predictions == -1)[0].tolist()
    num_samples = int(feature_matrix.shape[0])
    num_anomalies = len(anomalous_indices)

    os.makedirs(model_artifact.path, exist_ok=True)
    model_file = os.path.join(model_artifact.path, 'isolation_forest.pkl')
    with open(model_file, 'wb') as f:
        pickle.dump(detector, f)

    report = {
        'num_samples': num_samples,
        'feature_dim': int(feature_matrix.shape[1]),
        'num_anomalies_detected': num_anomalies,
        'anomalous_indices': anomalous_indices,
        'final_anomaly_score': final_anomaly_score,
        'per_sample_anomaly_scores': [float(s) for s in anomaly_scores],
    }

    index_path = os.path.join(features_dir.path, 'features_index.json')
    if os.path.exists(index_path):
        with open(index_path, 'r', encoding='utf-8') as f:
            index_data = json.load(f)
        records = index_data.get('records', [])
        report['anomalous_files'] = [
            records[i]['filename']
            for i in anomalous_indices
            if i < len(records)
        ]

    total_execution_time_sec = float(time.perf_counter() - start_time)
    report['total_execution_time_sec'] = total_execution_time_sec

    report_path = os.path.join(model_artifact.path, 'anomaly_report.json')
    with open(report_path, 'w', encoding='utf-8') as f:
        json.dump(report, f, indent=2)

    metrics.log_metric('total_execution_time_sec', total_execution_time_sec)
    metrics.log_metric('final_anomaly_score', final_anomaly_score)
    metrics.log_metric('num_samples', num_samples)
    metrics.log_metric('num_anomalies_detected', num_anomalies)
    metrics.log_metric('detected_anomaly_fraction', num_anomalies / num_samples)

    model_artifact.metadata['algorithm'] = 'IsolationForest'
    model_artifact.metadata['n_estimators'] = n_estimators
    model_artifact.metadata['contamination'] = contamination
    model_artifact.metadata['final_anomaly_score'] = final_anomaly_score
    model_artifact.metadata['total_execution_time_sec'] = (
        total_execution_time_sec
    )

    logger.info(
        'IsolationForest trained on %d samples (%d anomalies detected) | '
        'final_anomaly_score=%.6f | total_execution_time_sec=%.4fs',
        num_samples,
        num_anomalies,
        final_anomaly_score,
        total_execution_time_sec,
    )


@dsl.pipeline(
    name='image-processing-anomaly-detection-pipeline',
    description=(
        'Sequential KFP v2 pipeline that fetches and unpacks a simulated image batch, '
        'resizes and flattens images into structural feature matrices, and trains an '
        'Isolation Forest model to detect structural visual anomalies.'
    ),
)
def image_anomaly_detection_pipeline(
    source_uri: str = 's3://vision-datasets/batches/batch_001.tar.gz',
    num_images: int = 24,
    raw_width: int = 256,
    raw_height: int = 256,
    target_width: int = 224,
    target_height: int = 224,
    grayscale: bool = False,
    contamination: float = 0.15,
    n_estimators: int = 100,
    random_state: int = 42,
) -> None:
    """Define the sequential image processing, feature extraction, and anomaly 
    detection DAG."""
    fetch_task = fetch_image_batch(
        source_uri=source_uri,
        num_images=num_images,
        raw_width=raw_width,
        raw_height=raw_height,
        anomaly_fraction=contamination,
        seed=random_state,
    )
    fetch_task.set_display_name('Fetch Image Batch')

    extract_task = extract_visual_features(
        staging_dir=fetch_task.outputs['staging_dir'],
        target_width=target_width,
        target_height=target_height,
        grayscale=grayscale,
    )
    extract_task.set_display_name('Extract Visual Features')

    train_task = train_anomaly_detector(
        features_dir=extract_task.outputs['features_dir'],
        contamination=contamination,
        n_estimators=n_estimators,
        random_state=random_state,
    )
    train_task.set_display_name('Train Anomaly Detector')


if __name__ == '__main__':
    output_yaml = (
        sys.argv[1]
        if len(sys.argv) > 1
        else os.path.join(
            os.path.dirname(os.path.abspath(__file__)), 'pipeline.yaml'
        )
    )
    compiler.Compiler().compile(
        pipeline_func=image_anomaly_detection_pipeline,
        package_path=output_yaml,
    )
