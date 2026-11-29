# Upgrade SeaweedFS

Change the image tag in the Deployment to the desired version. You can find the available images [here](https://hub.docker.com/r/chrislusf/seaweedfs).

## Migrate the KFP bucket policy from 4.54 to 4.55

SeaweedFS 4.55 supplies an empty prefix when listing the bucket root. The
4.54 policy checks for an absent prefix. Update the bucket policy once during
the upgrade so existing profiles can browse root folders with their current
credentials. Fresh installations receive the 4.55 policy during provisioning.

1. Use an administrator's AWS CLI credentials and set `S3_ENDPOINT_URL` to the
   SeaweedFS S3 endpoint. From the repository root, export the policy and prepare
   a candidate. Keep the original file for rollback. Coordinate with other
   administrators so no one edits the policy between export and installation.

   ```sh
   aws --endpoint-url "$S3_ENDPOINT_URL" s3api get-bucket-policy \
     --bucket mlpipeline --query Policy --output text > policy-4.54.json
   python3 manifests/kustomize/third-party/seaweedfs/migrations/migrate_4_54_policy.py \
     < policy-4.54.json > policy-4.55.json
   diff -u <(jq -S . policy-4.54.json) <(jq -S . policy-4.55.json)
   ```

2. Review the diff in Bash. The only change should be the managed root-list rule
   replacing its missing-prefix test with an empty prefix and retaining the slash
   delimiter. An empty diff means the policy is current. If the conversion exits
   with an error, review the customized policy with its owner before proceeding.
   If the bucket has no policy, review the existing installation's isolation
   requirements before upgrading.

3. Roll out SeaweedFS 4.55 and the updated profile controller. Install the
   reviewed candidate with the administrator credentials after rollout.

   ```sh
   kubectl -n kubeflow rollout status deployment/seaweedfs
   kubectl -n kubeflow rollout status deployment/kubeflow-pipelines-profile-controller
   aws --endpoint-url "$S3_ENDPOINT_URL" s3api put-bucket-policy \
     --bucket mlpipeline --policy file://policy-4.55.json
   ```

4. Using an existing profile's credentials, verify that both forms of root
   browsing return its expected top-level prefixes. Also verify that listing
   another profile's private prefix returns `AccessDenied`.

   ```sh
   aws --endpoint-url "$S3_ENDPOINT_URL" s3api list-objects-v2 --bucket mlpipeline --delimiter /
   aws --endpoint-url "$S3_ENDPOINT_URL" s3api list-objects-v2 --bucket mlpipeline --delimiter / --prefix ''
   aws --endpoint-url "$S3_ENDPOINT_URL" s3api list-objects-v2 --bucket mlpipeline --prefix "private-artifacts/$OTHER_PROFILE/"
   ```

If rolling the deployment back to 4.54, use administrator credentials to restore
the saved policy with the same `put-bucket-policy` command and
`file://policy-4.54.json`. Reconcile any policy edits made since the upgrade
before restoring the backup.
