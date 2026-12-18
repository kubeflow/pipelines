#!/usr/bin/env bash
# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

# Go through the Kind node, since kubectl itself may be timing out.
set -uo pipefail
node="${CLUSTER_NAME:-kfp}-control-plane"
probe() {
  timeout -k 1 5 docker exec "$node" "$@"
}

echo "=== Kind etcd disk usage and node I/O pressure ==="
probe df -h /var/lib/etcd || echo "etcd filesystem unavailable"
probe cat /proc/pressure/io || echo "I/O pressure unavailable"

echo "=== Cumulative etcd latency histograms and proposal counters ==="
probe curl -fsS --max-time 4 http://127.0.0.1:2381/metrics |
  grep -E '^etcd_(disk_(wal_fsync|backend_commit)_duration_seconds_(bucket\{le="[0-9.+Inf]+"\}|sum|count)|server_(proposals_(failed_total|pending)|leader_changes_seen_total)) [0-9.eE+-]+$' ||
  echo "etcd metrics unavailable"

# Report only timestamps and fixed categories. Control-plane logs can include
# request bodies, keys and identities. crictl forwards both container streams.
for component in etcd kube-apiserver; do
  echo "=== $component warnings from the last 1000 lines ==="
  id=$(probe crictl ps --name "^$component$" -q | head -n 1)
  if [[ ! "$id" =~ ^[0-9a-f]+$ ]]; then
    echo "$component container unavailable"
    continue
  fi
  probe crictl logs --timestamps --tail 1000 "$id" 2>&1 |
    awk -v component="$component" '
      $1 !~ /^[0-9-]+T[0-9:.+-]+Z?$/ { next }
      /etcdserver: request timed out/ { print component, $1, "etcd request timeout"; next }
      /apply request took too long|slow fdatasync|slow disk/ { print component, $1, "slow storage operation"; next }
      /context deadline exceeded|request timed out/ { print component, $1, "request deadline exceeded" }
    ' | tail -n 20 || echo "$component logs unavailable"
done
