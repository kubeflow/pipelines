# Export and import pipeline data

Use **Pipelines → More actions (⋮) → Import / export namespace data…** to move data between
installations with separate databases. Both installations can continue accepting
new work during the overlap. This transfers metadata and definitions; artifact
files stay at their existing storage locations.

## Export from the source

1. Choose your namespace and open **Pipelines → More actions (⋮) → Import / export namespace data…**.
2. Optionally select a completed-history UTC time range. The range limits completed
   runs only; every archive includes all experiments, pipeline definitions and
   versions, tags, and schedules in the namespace, including unused definitions
   and empty experiments.
3. Select **Download archive** and save the downloaded JSON archive.

Active executions are excluded. Let old runs finish and export another batch
before retiring the old installation. Keep selected completed runs and their
metadata unchanged while exporting: SQL, Kubernetes resources, and (on 2.18)
MLMD do not share one transaction.

Archives can contain parameters, runtime manifests and storage references. Share
and retain them as you would the original namespace data. An archive contains no
artifact file bytes and no pod log files.

## Validate and import in the destination

1. Open the destination installation, select the same namespace name, and open
   **Pipelines → More actions (⋮) → Import / export namespace data…**.
2. Select the archive. A name prefix helps avoid collisions with existing
   experiments and pipelines, such as the destination's `Default` experiment.
3. Select **Validate archive**. Review the resource counts and warnings. Resolve
   any reported conflicts before continuing.
4. Select **Import metadata**. Validation does not reserve the destination indefinitely;
   import rechecks permissions and conflicts before publishing data.

Changing the file, name prefix or namespace invalidates the preview. The server
also validates requests independently of the UI. Identical repeated imports
reuse their own previously imported data; they do not overwrite unrelated native
resources. Use the same archive and options after an interrupted request. This is a
snapshot transfer, not continuous synchronization: changes to previously imported
definitions can conflict with later batches. Adding pipeline versions is supported;
existing explicit Kubernetes-catalog defaults are retained. SQL catalogs keep
their normal newest-version selection, so adding a newer version can change which
version a floating schedule uses. Keep existing version contents and schedule
definitions stable until the transfer is complete.

Imported resource IDs may change, especially when Kubernetes assigns catalog or
schedule IDs. Relationships inside the archive are mapped to the destination IDs.
The destination keeps its own default-experiment setting, migration state and
runtime configuration. Namespace remapping and cross-generation imports are not
supported. Source and destination must use the same database engine and matching
release schemas. Use the transfer implementation from the
same storage generation: master/native archives and release-2.18/MLMD archives
are different formats.

## Schedules and historical runs

Schedules are created as valid destination schedules with **Enabled = false** and
**No catch-up = true**. Source scheduling progress is not copied. Review their
service account, parameters and trigger settings in **Recurring runs** before
explicitly enabling them. Catch-up stays disabled unless you choose to change it,
so enabling an old schedule does not replay its missed intervals automatically.
Single-user installations with runtime plugins require catalog-backed schedules;
recreate inline-only schedules against a saved pipeline definition before export.

Completed runs remain history. They can be viewed, archived and deleted; attempts
to retry, terminate, recreate their imported ID, or report runtime changes are
rejected. Submit a new run to execute the pipeline in the destination. Imported
history is excluded from execution-cache reuse. Destination retention policies
still apply to original finish times and archive states.

## Shared artifact storage

When the installations use the same bucket and paths, there is nothing to copy.
The destination must have permission and configuration to read the original URIs.
Import does not verify every external object or grant bucket access. Keep the
bucket and required credentials after deleting the source cluster.

### Imported artifact previews on shared storage

In multi-user mode, the run artifact-read API accepts imported manifest keys
under `private-artifacts/<destination namespace>/` by default. A transferred
manifest's object key cannot authorize a read from another namespace's storage.
If the source used a different root, an operator can explicitly grant that
namespace a unique root in the destination API server's
`KFP_IMPORTED_ARTIFACT_ROOTS` environment variable:

```json
{"tenant-a":[{"bucket":"mlpipeline","prefix":"legacy-tenant-a/"}]}
```

The bucket must match the API server's configured object-store bucket. Prefixes
must end in `/`, and roots for different namespaces must not overlap. A shared
flat root containing multiple tenants cannot be safely granted; move or copy
those artifacts into separate roots before enabling previews. This policy only
controls imported run artifact reads; it does not copy objects or alter
historical logs.

### Historical logs on shared storage

Imported completed runs can read their original `main` log archives when the
destination uses the same configured store/bucket and a matching namespace/workflow
archive layout. The importer preserves the original workflow name and runtime
manifest even when it assigns a new run ID. No log copying, re-import, or per-run
approval is needed for records retaining that scope. Legacy standalone records
with an empty logical namespace use the operator-configured runtime namespace,
which standalone transfer requires to match between installations.

For multi-user deployments, current destination `readLog` authorization must cover
that original workflow name in the same namespace. Namespace permissions must
represent the same tenant/data authority in both installations. Sharing a bucket,
an archive digest, or a submitted source identifier does not grant access. Keys
outside the authorized namespace/workflow path, alternate buckets/endpoints, and
records missing required scope are rejected. Custom layouts must match the
operator-controlled `KFP_LOG_ARCHIVE_KEY_FORMAT` on both the API and UI.

Imported histories are archive-only in both multi-user and standalone mode: a
matching Pod or Workflow in the destination is never consulted. Live source Pod
logs are not transferred. Keep the original archive objects and configured
credentials available after retiring the source cluster. Roll out the API server
before the UI and verify an imported archived log after both are updated.

The 2.18-to-3.0 format conversion is separate work tracked in
[PR #14729](https://github.com/kubeflow/pipelines/pull/14729). Use a destination build
containing that converter for cross-generation imports; the log-access fix does
not itself add archive-format conversion.

## Permissions, limits and recovery

Export requires namespace read permissions for experiments, pipelines, runs and
schedules. Import requires namespace list/create permissions and applicable
service-account permissions for imported schedules. Shared-read mode does not
bypass transfer authorization. Native-storage installations also require the
corresponding artifact permissions. Users never provide database credentials.

Archives are limited to 256 MiB of metadata. Use smaller completed-history time ranges
for larger histories; retain the same name prefix across batches. One transfer at
a time runs per API-server process; a busy server asks the client to retry. Native
archives also have limits of 1,000 completed runs, 20,000 history rows, and
10,000 catalog/schedule objects. Narrow time ranges for history limits; the
complete catalog must fit in one archive.

The API server interrupts a stalled export if a 32 KiB write takes two minutes.
Each completed write restarts the timer. The download can take longer than two
minutes overall. If a download stops early, discard the partial file and retry
the export. Canceling a download also releases the transfer slot once the write stops.

Validation does not create Kubernetes resources or write MLMD. A real import can
stage catalog objects, **disabled** schedule objects and (on 2.18) metadata before
its SQL commit. These systems cannot commit atomically. If interrupted, staged
objects may be visible even though SQL history has not been published. Retry the
same archive and options: provenance and content checks allow reuse of the
transfer's own staged resources. Do not enable or edit staged schedules or remove
shared staged metadata while recovering an import. A lost response during SQL
commit can mean the commit succeeded; repeat import detects the existing receipt.

## HTTP API

These are authenticated HTTP file-transfer endpoints, not gRPC methods. They use
the installation's normal authentication mechanism. The machine-readable contract
is maintained in `backend/api/v2/transfer.openapi.yaml`.

- `POST /apis/v2/transfer/export?namespace=NAME`, with
  `Content-Type: application/json` and body `{}`. Optional `completed_after` and
  `completed_before` values are Unix timestamps in seconds.
- `POST /apis/v2/transfer/import?namespace=NAME&dry_run=true&name_prefix=imported-`,
  with the raw archive as the `application/json` request body. Validation is the
  default; set `dry_run=false` to apply.

Import responses contain resource `counts`, `imported` and `skipped` counts,
`dry_run`, and `warnings`. Upload and download archive bytes without parsing and
reserializing numbers in JavaScript; doing so can lose precision above `2^53`.
