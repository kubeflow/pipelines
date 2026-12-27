# Log reader baseline

This local experiment measures the finite polling path for
[#15521](https://github.com/kubeflow/pipelines/issues/15521). It starts a disposable single-node
Kind cluster with a private kubeconfig. It runs the built Node UI on loopback and compares
`STREAM_LOGS_FROM_SERVER_API=false` and `true` through the same `/pipeline/k8s/pod/logs` URL.
Both paths contact the KFP API for run-scoped reads. With direct delivery the UI also reads
Kubernetes or storage. With API delivery the UI's configured infrastructure clients point to
a local 403 responder. Any contact with that responder fails the test.

## Run from the repository root

Use Bash, Docker, Kind, kubectl, curl, OpenSSL and the repository's Node and npm versions.
Allow roughly ten minutes for polling and several minutes for bursts. Use a local, single-platform
API image for the Kind node architecture with the same revision as the frontend.

```sh
npm ci --prefix frontend
npm --prefix frontend/server run build
export LOG_API_IMAGE=kfp-log-load:$(git rev-parse --short HEAD)
docker build -t "$LOG_API_IMAGE" -f backend/Dockerfile .
suite=test/frontend-integration-test/log-load
"$suite/run.sh" >poll.jsonl 2>poll.log
node "$suite/report.mjs" <poll.jsonl >poll.md
BURST=1 "$suite/run.sh" >burst.jsonl 2>burst.log
node "$suite/report.mjs" <burst.jsonl >burst.md
```

Each invocation creates and removes its own cluster.
At teardown the fixture logs Kubernetes client waits and the MariaDB
connection limit, peak usage and cumulative refusals.
Keep the JSON lines with the commit,
image IDs, tool versions and machine limits. Redirect stderr to avoid timing the terminal.
The reporter rejects incomplete series and exits nonzero for request failures after printing
the tables. Check both exit codes. A clean run only establishes response correctness for
this workload. Run the reporter checks without a cluster with
`node --test test/frontend-integration-test/log-load/report.test.mjs` from the repository root.

## Workload

- One API pod per mode (500m CPU and 256 MiB requested, 2 CPU and 1 GiB limits),
  one MariaDB, one SeaweedFS and two
  namespaces with identically named pods. One UI process runs at a time. The standalone
  case uses the same partitioned archive layout. Multi-user checks use distinct synthetic
  user headers and namespace roles. Only the fixture cluster is suitable for this setup.
- Each series starts with an untimed check of both tenants, both sizes and both sources,
  then runs 0, 10, 50, 100, 250 and finally 0 viewers for recovery. Every viewer reads
  a whole log once per ten seconds, evenly staggered over two cycles. The separate burst
  profile starts one wave at one second in each five-second interval. Requests time out
  after eight seconds. A trial waits for outstanding client requests before the next
  trial. The load levels form a continuous ramp. Server queues can carry over between
  levels. After recovery, leave the API idle for three seconds in standalone and one
  minute in multi-user mode before the next reader's preflight.
- The mix cycles through 4 KiB and 256 KiB pod and imported archive logs. Tenant A
  generates 80% of log requests. Each response must match the expected source, tenant,
  pod and full byte sequence. Preflight and measurement use the real handlers.
- Independent clients offer five run lists and five task lists each second directly to
  the same KFP API, alternating tenants. The target is zero failed requests. Inspect
  changes of 10% or more in either p95 against that series' initial no-log interval.
  These short windows are exploratory and do not define supported capacity.

## Reading the results

Latencies are nearest-rank p95 milliseconds for successful requests. TTFB starts at dispatch
and ends with the first body chunk. MiB/s counts validated logs over the entire interval,
including drain. Peak in flight counts outstanding client log requests. Inspect `sent - at`
in the raw rows for scheduler delay, `error` for failed responses, and `retry` for Retry-After.
The raw data includes per-tenant timings, one-second UI samples (including open connections),
and five-second kubelet CPU, RSS and network counters for KFP, Kubernetes, MariaDB and storage.
CPU is average cores over the sampled interval. RSS is the largest sampled resident size.
The UI peak includes the initial sample and the final sample after requests drain.
Kubelet timestamps can lag trial boundaries. API CPU is omitted for short bursts.

The host UI uses kubectl port forwarding to the API and storage. This affects connection
cost and throughput. The stub endpoints check configured access only. Production isolation
still requires real deployment policy tests. Repeat with randomized order and longer windows
on representative infrastructure before interpreting small differences. The default-change
gate also needs submissions, sustained follows, slow clients, cancellation, overload and
recovery checks, repeat trials and explicit capacity budgets.

## Follow capacity and reader rollback

Run this separate smoke check on an ephemeral Linux runner with passwordless
`sudo`, `unshare`, `setpriv` and `ip`. Build the UI server as above. For
`GATES=1`, use an API image that includes the log admission limits from
[#16518](https://github.com/kubeflow/pipelines/pull/16518). The baseline
API accepts the extra follow instead of returning 429. `LOG_FOLLOW_LIMIT`
only tells the driver how many simultaneous follows to expect for one
multi-user caller. It must match the image's limit (four in #16518).
The standalone check expects 16 global follows.

From the repository root, set `API_SRC` to a checkout containing #16518
and build the image for the Kind node architecture:

```sh
export LOG_API_IMAGE=kfp-log-load:$(git -C "$API_SRC" rev-parse --short HEAD)
docker build -t "$LOG_API_IMAGE" -f "$API_SRC/backend/Dockerfile" "$API_SRC"
GATES=1 LOG_FOLLOW_LIMIT=4 ./test/frontend-integration-test/log-load/run.sh
node --test test/frontend-integration-test/log-load/gates.test.mjs
```

For each mode, restart the built Node server with the direct reader, switch
to the API reader, then restart with the direct reader again. Check live
and imported bytes and multi-user denial on both sides of the switch.
During API reads, run Node without elevated privileges in a network namespace
with loopback only. Unix sockets connect the client to the UI and the UI to
the fixture API. The UI receives a test kubeconfig pointing at a local 403
responder. Any contact with that responder fails the check.

The driver opens long-lived follows through the HTTP API because the UI
adapter issues finite reads. Hold an active reader, a slow reader and idle
streams, verify 429 and retry guidance at saturation, and read the other
tenant's logs and metadata through repeated probes. Abort streams and check
that a new batch can refill tenant A after one second. Tenant B then
opens up to the same number within the remaining global capacity. With
`LOG_FOLLOW_LIMIT=4` this checks eight of sixteen slots (four per tenant). The slow reader does not guarantee socket backpressure. A nonzero exit
fails the smoke check. This exercises a reader restart, not a rolling
deployment. It does not establish p95 or supported capacity.

## Run submission latency

Use `SUBMIT=1 "$suite/run.sh" >submit.jsonl 2>submit.log` on the disposable
fixture. Then run `node "$suite/report.mjs" <submit.jsonl >submit.md`.
This profile downloads Argo CRDs from GitHub at runtime and grants each fixture tenant permission
to create runs and experiments in its namespace. It measures real inline
pipeline submission through API acceptance, Workflow creation and SQL
persistence. No Workflow controller runs, so no submitted task executes.

The profile offers four run lists, four task lists and one submission per
second. A multi-user submission without an experiment ID checks create
permission twice, once before resolving the default experiment and again
on the resolved namespace. The untimed preflight submits for both tenants.
Each write must return a new run ID and the submitted display name.
The list probe requests the four oldest runs to keep the seeded runs in
view. The reporter checks request counts, includes failures and compares
each operation's p95 to its own no-log baseline. The report flags increases of
10% or more separately from request failures. A zero exit status does not
qualify a deployment. The short burst profile has only five submissions per interval.
