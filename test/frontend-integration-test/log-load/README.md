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

- One API pod per mode (2 CPU, 1 GiB limit each), one MariaDB, one SeaweedFS and two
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
