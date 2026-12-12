# Output Artifact

An *output artifact* is an output emitted by a pipeline component, which the
Kubeflow Pipelines UI understands and can render as rich visualizations. It’s
useful for pipeline components to include artifacts so that you can provide for
performance evaluation, quick decision making for the run, or comparison across
different runs. Artifacts also make it possible to understand how the pipeline’s
various components work. An artifact can range from a plain textual view of the
data to rich interactive visualizations.

## Migrating from the Python visualization server

Starting with KFP 2.18.4, the API server no longer serves
`POST /apis/v1beta1/visualizations/{namespace}` or the
`VisualizationService.CreateVisualizationV1` RPC. The v1beta1 and v2beta1
client definitions for the legacy service are removed. The V1 Run Details
page no longer offers the Python visualization creator or automatically
generates TFX reports for ExampleStatistics, Schema, ExampleAnomalies, or
ModelEvaluation. Existing components that write their own reports can keep
using the artifact viewers.

Instead of asking the server to execute Python, generate HTML within a pipeline
component and write it to a `dsl.HTML` output:

```python
from kfp import dsl


@dsl.component
def create_report(report: dsl.Output[dsl.HTML]):
    with open(report.path, 'w') as output:
        output.write('<html><body><h1>Evaluation report</h1></body></html>')
```

Install any plotting, TFDV, or TFMA dependencies in the component's image, and
export a self-contained HTML report there. The UI displays the resulting
artifact without a separate visualization service. Scalar metrics, ROC curves,
confusion matrices, HTML/Markdown artifacts, supported legacy UI metadata
viewers, and TensorBoard retain their existing rendering paths.

### Deployment cleanup

New manifests no longer deploy `ml-pipeline-visualizationserver`. Applying
updated YAML with `kubectl apply` alone does not delete resources omitted from
it. After migrating direct API consumers, remove the old Deployment, Service,
and ServiceAccount named `ml-pipeline-visualizationserver` from the KFP namespace.
For Istio installations, also remove its AuthorizationPolicy and DestinationRule.
Check for copies in user namespaces left by older profile controllers or custom
deployments. Remove service-specific image overrides,
NodePorts, and RBAC grants from custom overlays. Remove
`ENABLE_PYTHON_VISUALIZATIONS`, `ALLOW_CUSTOM_VISUALIZATIONS`,
`VISUALIZATIONSERVICE_NAME`, and `VISUALIZATIONSERVICE_PORT`. Apply the
updated cluster roles to remove the obsolete visualization permission. Do not remove the TensorBoard
viewer controller or artifact-proxy deployments.

Replace `kubeflow` with your KFP installation namespace:

```bash
kubectl -n kubeflow delete deployment,service,serviceaccount ml-pipeline-visualizationserver --ignore-not-found
# Istio installations only:
kubectl -n kubeflow delete authorizationpolicy,destinationrule ml-pipeline-visualizationserver --ignore-not-found
# Find copies left by older profile controllers:
kubectl get deployment,service -A -l app=ml-pipeline-visualizationserver
```

For each user namespace returned by the last command, verify that its consumers
have migrated, then repeat the applicable delete commands with that namespace.
Custom deployments may use different labels; inspect those separately.

## Next steps

* Read an [overview of Kubeflow Pipelines](../overview.md).
* Follow the [pipelines quickstart guide](../getting-started.md)
  to deploy Kubeflow and run a sample pipeline directly from the Kubeflow
  Pipelines UI.
* Read more about the available
  [output viewers](https://www.kubeflow.org/docs/components/pipelines/legacy-v1/sdk/output-viewer/)
  and how to provide the metadata to make use of the visualizations
  that the output viewers provide.

  Dataset and Model artifacts can also carry optional, producer-generated
  [content previews](../user-guides/data-handling/artifacts.md#dataset-and-model-previews).
  These are lazy-loaded JSON snapshots under the same artifact: bounded dataset
  rows/columns (including Parquet-backed datasets), or model configuration and
  structural summaries. They need no additional visualization service or container.
  Automatic generation is enabled by default. The SDK previews supported
  Python-component dataframe and
  XGBoost/PyTorch/Transformers directory outputs without manual adapter calls
  or deployment configuration. Set `PipelineConfig(artifact_previews=False)`
  to disable generation throughout a pipeline, or use
  `@dsl.component(artifact_previews=False)` for individual components.
