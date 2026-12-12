# Upgrade SeaweedFS

Change the image tag in the Deployment to the desired version. You can find the available images [here](https://hub.docker.com/r/chrislusf/seaweedfs).

## Upgrade from 4.54 to 4.57

Roll out the updated profile controller along with SeaweedFS. On the next
enabled profile sync (scheduled hourly even on an idle cluster), the controller
updates the KFP-managed bucket policy to allow root browsing with an empty
prefix and a slash delimiter. Existing profile credentials remain valid.
The controller keeps the original absent-prefix rule so browsing still works
if the controller rolls out first or SeaweedFS rolls back to 4.54. It also
preserves additional operator statements.

If SeaweedFS is unavailable, existing profiles keep their credentials and
continue reconciling other resources. The next sync retries the migration.
New profiles wait for policy setup before receiving credentials. For an
existing policy, the controller requires the original KFP `DenyOtherDeepList`
rule and checks for additional grants of `s3:ListBucket`, including wildcards.
If it cannot verify isolation, it logs the problem and withholds new keys.
Review any custom listing grants before provisioning more profiles.

If you customized the KFP-managed statements, the controller leaves the policy
in place. Since 4.55, SeaweedFS evaluates the root as an empty `s3:prefix`.
Check that your root browsing rule allows that prefix with `s3:delimiter`
equal to `/`.
