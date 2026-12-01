# Upgrade SeaweedFS

Change the image tag in the Deployment to the desired version. You can find the available images [here](https://hub.docker.com/r/chrislusf/seaweedfs).

## Upgrade from 4.54 to 4.55

Roll out the updated profile controller along with SeaweedFS. On the next
enabled profile sync (scheduled hourly even on an idle cluster), the controller
updates the KFP-managed bucket policy to allow root browsing with an empty
prefix and a slash delimiter. Existing profile credentials remain valid.
Additional operator statements are preserved.

If you customized the KFP-managed statements, the controller leaves the policy
in place. Review your root browsing rule: SeaweedFS 4.55 evaluates the root as
an empty `s3:prefix`, and folder browsing uses `s3:delimiter` equal to `/`.
