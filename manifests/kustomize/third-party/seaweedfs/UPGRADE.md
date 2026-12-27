# Upgrade SeaweedFS

Change the image tag in the Deployment to the desired version. Available images
are listed [here](https://hub.docker.com/r/chrislusf/seaweedfs).

## Administrator credentials

The bundled manifests use a publicly known default. Replace it with credentials
unique to the installation before deployment. If the automatic migration from
#15502 ran, preserve the generated Secrets and configure the manifests to use
the current credentials before applying them. Restoring the old Secret does
not undo changes to persistent IAM state. Verify storage and client access
before pruning any migration resources.

## Upgrade from 4.54 to 4.58

Roll out the updated profile controller along with SeaweedFS. On the next
enabled profile sync (scheduled hourly even on an idle cluster), the controller
updates the KFP-managed bucket policy to allow root browsing with an empty
prefix and a slash delimiter. Existing profile credentials remain valid.
The controller keeps the original absent-prefix rule so browsing still works
if the controller rolls out first or SeaweedFS rolls back to 4.54. It also
preserves additional operator statements. If you edited the managed rules,
the controller skips automatic migration. Since 4.55, root browsing requires
an empty `s3:prefix` with `s3:delimiter` set to `/`.

If SeaweedFS is unavailable, existing profiles keep their credentials and
continue reconciling other resources. The next sync retries the migration.

## Recover new profile provisioning after a policy error

If the controller cannot verify listing isolation, it returns HTTP 503 for
profiles that need new credentials. Existing profiles keep their keys.
Check the profile controller logs for bucket policy errors. For a storage
outage, restore access to SeaweedFS and allow the next sync to retry.

For a customized policy on the bundled `mlpipeline` bucket:

1. Save a copy of the current bucket policy. Check that it is valid JSON
   with a `Statement` array.
2. Restore the KFP statements verbatim from the
   [4.54 policy](../../base/installs/multi-user/pipelines-profile-controller/testdata/4.54-bucket-policy.json)
   for an unmigrated bucket, or compare with the policy in
   [the controller](../../base/installs/multi-user/pipelines-profile-controller/sync.py)
   after migration. Preserve the original absent-prefix rule on upgraded
   buckets so rollback to 4.54 still works.
3. Check for changes to `DenyOtherDeepList` and for additional Allow rules
   matching `s3:ListBucket`, `s3:ListBucketVersions` or
   `s3:ListBucketMultipartUploads`. The controller rejects unrecognized
   listing grants even when scoped by conditions or expressed with wildcards.
   Remove those extra grants after reviewing their impact. Preserve unrelated
   operator statements.
4. Apply the corrected policy and wait for the next profile sync. Verify
   that the new profile receives its `mlpipeline-minio-artifact` Secret and
   can browse the root with a slash delimiter.
