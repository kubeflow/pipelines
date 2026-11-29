# Upgrade SeaweedFS

Change the image tag in the Deployment to the desired version. You can find the available images [here](https://hub.docker.com/r/chrislusf/seaweedfs).

## Existing Kubeflow profiles on 4.54

Apply the updated profile controller along with SeaweedFS 4.55. Once both
deployments finish rolling out, trigger reconciliation of enabled namespaces so
users can browse the root of the artifact bucket immediately.

```sh
kubectl -n kubeflow rollout status deployment/seaweedfs
kubectl -n kubeflow rollout status deployment/kubeflow-pipelines-profile-controller
kubectl annotate namespaces -l pipelines.kubeflow.org/enabled=true \
  pipelines.kubeflow.org/storage-upgrade="$(date -u +%s)" --overwrite
```

Before declaring the upgrade complete, use an existing profile's S3 endpoint and
credentials to verify that both forms of root listing return the expected
top-level prefixes. Use a profile with existing artifacts for this check.

```sh
aws --endpoint-url "$S3_ENDPOINT_URL" s3api list-objects-v2 --bucket mlpipeline --delimiter /
aws --endpoint-url "$S3_ENDPOINT_URL" s3api list-objects-v2 --bucket mlpipeline --delimiter / --prefix ''
```

If listing remains denied, check the profile-controller logs and the bucket's
policy. The controller migrates the root-list rule in a recognized managed
policy and preserves additional operator statements. Operators who replaced
the managed policy should review their own listing rules.
