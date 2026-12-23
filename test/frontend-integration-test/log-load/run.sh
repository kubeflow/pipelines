#!/usr/bin/env bash
# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

# Exercise the built UI against a local API image without touching an existing cluster.
set -euo pipefail
# Keep stdout exclusively for the measured JSON lines.
exec 3>&1 1>&2
cd "$(dirname "$0")/../../.."
: "${LOG_API_IMAGE:?Set LOG_API_IMAGE to a local KFP API server image with /bin/apiserver and /config}"
docker image inspect "$LOG_API_IMAGE" >/dev/null
test -f frontend/server/dist/app.js || {
  echo 'Build the UI server before running the log tests.' >&2
  exit 1
}

tmp=$(mktemp -d)
export KUBECONFIG="$tmp/kube"
cluster="kfp-load-$(openssl rand -hex 5)"
forwards=()
cleanup() {
  for pid in "${forwards[@]:-}"; do
    if [[ -n "$pid" ]]; then
      kill "$pid" 2>/dev/null || true
      wait "$pid" 2>/dev/null || true
    fi
  done
  # Keep client-side rate-limit evidence with the fixture log, before teardown.
  for api in api-true-main api-false-main; do
    echo "Kubernetes client waits for $api"
    kubectl logs "$api" --request-timeout=5s 2>/dev/null | grep 'client-side throttling' || true
  done
  echo "MariaDB connection budget and cumulative pressure"
  kubectl exec -i logs-db --request-timeout=5s -- sh -c \
    'MYSQL_PWD="$MARIADB_PASSWORD" mariadb -u fixture mlpipeline' <<'SQL' || true
SHOW VARIABLES LIKE 'max_connections';
SHOW GLOBAL STATUS LIKE 'Max_used_connections';
SHOW GLOBAL STATUS LIKE 'Connection_errors_max_connections';
SQL
  kind delete cluster --name "$cluster" || true
  rm -rf "$tmp"
}
trap cleanup EXIT
kind create cluster --name "$cluster" --wait 120s
kind load docker-image "$LOG_API_IMAGE" --name "$cluster"
if [[ ${SUBMIT:-0} == 1 ]]; then
  # Register the API for real submissions. No workflow controller is installed,
  # so these measurements end at persistence and Workflow creation.
  kubectl apply -k manifests/kustomize/third-party/argo/installs/namespace/cluster-scoped
  kubectl wait --for=condition=Established crd/workflows.argoproj.io --timeout=90s
fi
kubectl create serviceaccount logs-api
kubectl create clusterrole logs-review --verb=create --resource=subjectaccessreviews.authorization.k8s.io
kubectl create clusterrolebinding logs-review --clusterrole=logs-review --serviceaccount=default:logs-api

for tenant in a b; do
  ns="logs-$tenant"
  kubectl create namespace "$ns"
  if [[ ${SUBMIT:-0} == 1 ]]; then
    kubectl -n "$ns" create serviceaccount pipeline-runner
    kubectl -n "$ns" create role submit-workflows --verb=create --resource=workflows.argoproj.io
    kubectl -n "$ns" create rolebinding submit-workflows --role=submit-workflows --serviceaccount=default:logs-api
    kubectl -n "$ns" create -f - <<YAML
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: submit-runs
rules:
- apiGroups: [pipelines.kubeflow.org]
  resources: [runs, experiments]
  verbs: [create]
YAML
    kubectl -n "$ns" create rolebinding submit-runs --role=submit-runs --user="$tenant@example.test"
  fi
  kubectl -n "$ns" create role log-pods --verb=get --resource=pods,pods/log
  kubectl -n "$ns" create rolebinding log-pods --role=log-pods --serviceaccount=default:logs-api
  # Runs are API resources checked by SubjectAccessReview, without a matching CRD.
  kubectl -n "$ns" create -f - <<YAML
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: reader
rules:
- apiGroups: [pipelines.kubeflow.org]
  resources: [runs]
  resourceNames: [shared-wf]
  verbs: [get, readLog]
- apiGroups: [pipelines.kubeflow.org]
  resources: [runs]
  verbs: [list]
YAML
  kubectl -n "$ns" create rolebinding reader --role=reader --user="$tenant@example.test"
  for pod in live-pod init-driver; do
    lines=32
    if [[ $pod == init-driver ]]; then lines=2048; fi
    record=$(printf "live-%s-%-120s" "$tenant" "$pod")
    kubectl -n "$ns" create -f - <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: $pod
  labels:
    pipeline/runid: run-$tenant
spec:
  automountServiceAccountToken: false
  restartPolicy: Never
  containers:
  - name: main
    image: busybox:1.37
    command: ["sh", "-c", "yes '$record' | head -n $lines; sleep 3600"]
YAML
  done
done
kubectl run archive --image=ghcr.io/chrislusf/seaweedfs:4.54 --restart=Never \
  --overrides='{"spec":{"automountServiceAccountToken":false}}' \
  -- server -s3 -dir=/data -ip=127.0.0.1 -ip.bind=0.0.0.0
openssl rand -hex 24 | tr -d '\n' | kubectl create secret generic logs-db --from-file=password=/dev/stdin
kubectl create -f - <<'YAML'
apiVersion: v1
kind: Pod
metadata:
  name: logs-db
spec:
  automountServiceAccountToken: false
  containers:
  - name: mariadb
    image: mariadb:11.4
    env:
    - name: MARIADB_DATABASE
      value: mlpipeline
    - name: MARIADB_USER
      value: fixture
    - name: MARIADB_PASSWORD
      valueFrom:
        secretKeyRef:
          name: logs-db
          key: password
    - name: MARIADB_RANDOM_ROOT_PASSWORD
      value: "1"
    readinessProbe:
      exec:
        command: ["healthcheck.sh", "--connect", "--innodb_initialized"]
      periodSeconds: 3
YAML
kubectl wait --for=condition=Ready pod/logs-db --timeout=180s
kubectl wait --for=condition=Ready pod/archive --timeout=180s

# Let kubectl reserve a free local port, and wait for its listener to start.
forward() {
  local pod=$1 port=$2 log="$tmp/$1.log"
  kubectl port-forward --address 127.0.0.1 "pod/$pod" ":$port" >"$log" 2>&1 &
  forwards+=("$!")
  for ((i=0; i<100; i++)); do
    local_port=$(sed -nE 's/^Forwarding from 127\.0\.0\.1:([0-9]+) .*/\1/p' "$log")
    if [[ -n "$local_port" ]]; then return; fi
    sleep 0.1
  done
  cat "$log" >&2
  return 1
}
forward archive 8333
archive_port=$local_port
bucket="http://127.0.0.1:$local_port/mlpipeline"
curl -fsS --retry 10 --retry-all-errors --retry-delay 1 -X PUT "$bucket"
for tenant in a b; do
  for pod in live-pod init-driver; do
    lines=32
    if [[ $pod == init-driver ]]; then lines=2048; fi
    awk -v n="$lines" -v tenant="$tenant" -v pod="$pod" 'BEGIN {
      for(i=0;i<n;i++) printf "past-%s-%-120s\n",tenant,pod
    }' >"$tmp/archive"
    key="private-artifacts/logs-$tenant/shared-wf/2026/12/10/$pod/main.log"
    curl -fsS -X PUT --data-binary @"$tmp/archive" "$bucket/$key"
    kubectl -n "logs-$tenant" wait --for=condition=Ready "pod/$pod" --timeout=120s
  done
done

start_api() {
  local mode=$1 db_ip store_ip
  local namespace='valueFrom: {fieldRef: {fieldPath: metadata.namespace}}'
  local layout=''
  if [[ $mode == false ]]; then
    namespace="value: logs-a"
    # Standalone opts into the same partitioned layout multi-user uses by default.
    layout='private-artifacts/{{workflow.namespace}}/{{workflow.name}}/{{workflow.creationTimestamp.Y}}/{{workflow.creationTimestamp.m}}/{{workflow.creationTimestamp.d}}/{{pod.name}}'
  fi
  local pod="api-$mode-main"
  db_ip=$(kubectl get pod logs-db -o jsonpath='{.status.podIP}')
  store_ip=$(kubectl get pod archive -o jsonpath='{.status.podIP}')
  kubectl create -f - <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: $pod
spec:
  serviceAccountName: logs-api
  containers:
  - name: server
    resources:
      requests: {cpu: 500m, memory: 256Mi}
      limits: {cpu: "2", memory: 1Gi}
    image: "$LOG_API_IMAGE"
    imagePullPolicy: Never
    command: ["/bin/apiserver"]
    args: ["-config", "/config", "-collectMetricsFlag=false", "-logtostderr=true"]
    env:
    - {name: DBCONFIG_MYSQLCONFIG_HOST, value: "$db_ip"}
    - {name: DBCONFIG_MYSQLCONFIG_PORT, value: "3306"}
    - {name: DBCONFIG_MYSQLCONFIG_USER, value: fixture}
    - name: DBCONFIG_MYSQLCONFIG_PASSWORD
      valueFrom:
        secretKeyRef:
          name: logs-db
          key: password
    - {name: OBJECTSTORECONFIG_HOST, value: "$store_ip"}
    - {name: OBJECTSTORECONFIG_PORT, value: "8333"}
    - {name: OBJECTSTORECONFIG_REGION, value: us-east-1}
    - {name: OBJECTSTORECONFIG_SECURE, value: "false"}
    - {name: MULTIUSER, value: "$mode"}
    - {name: KFP_LOG_ARCHIVE_KEY_FORMAT, value: "$layout"}
    - {name: POD_LOG_CONTAINER_NAME, value: main}
    - {name: KUBEFLOW_USERID_HEADER, value: kubeflow-userid}
    - {name: KUBEFLOW_USERID_PREFIX, value: ""}
    - {name: POD_NAME, valueFrom: {fieldRef: {fieldPath: metadata.name}}}
    - {name: POD_NAMESPACE, $namespace}
    readinessProbe:
      httpGet: {path: /apis/v2/healthz, port: 8888}
      periodSeconds: 3
YAML
  kubectl wait --for=condition=Ready "pod/$pod" --timeout=120s || {
    kubectl get pods -o wide
    kubectl get events --field-selector "involvedObject.name=$pod" | tail -8
    kubectl logs "$pod" --tail=120 | grep -Ei 'fatal|fail|error|panic|^F[0-9]|initialized' | grep -Eiv 'secret|password|dsn|mysql:|@tcp' | head -18 || true
    return 1
  }
  forward "$pod" 8888
}

start_api true
multi_port=$local_port
kubectl exec -i logs-db -- sh -c 'MYSQL_PWD="$MARIADB_PASSWORD" mariadb -u fixture mlpipeline' \
  < test/frontend-integration-test/log-load/seed.sql

start_api false
standalone_port=$local_port
export LOAD_NODE="$cluster-control-plane"
mkdir "$tmp/static"
cp frontend/index.html "$tmp/static/"

if [[ ${GATES:-0} == 1 ]]; then
  kubectl -n logs-a create -f - <<'YAML'
apiVersion: v1
kind: Pod
metadata:
  name: growing
  labels:
    pipeline/runid: run-a
spec:
  automountServiceAccountToken: false
  restartPolicy: Never
  containers:
  - name: main
    image: busybox:1.37
    command: ["sh", "-c", "while :; do yes live-a-growing | head -n 64; sleep 1; done"]
YAML
  kubectl -n logs-a wait --for=condition=Ready pod/growing --timeout=120s
  for attempt in {1..15}; do
    if kubectl -n logs-a logs growing -c main --tail=1 | grep -qx live-a-growing; then
      break
    fi
    if (( attempt == 15 )); then
      echo "Growing pod did not produce the expected logs" >&2
      exit 1
    fi
    sleep 1
  done
  node test/frontend-integration-test/log-load/gates.mjs "$standalone_port" "$multi_port" "$tmp" "$archive_port" | tee "$tmp/gates.jsonl" >&3
  for mode in standalone multi; do
    if ! grep -Fxq "{\"mode\":\"$mode\",\"rollback\":\"passed\"}" "$tmp/gates.jsonl"; then
      echo "Missing rollback result for $mode" >&2
      exit 1
    fi
  done
else
  node test/frontend-integration-test/log-load/measure.mjs "$standalone_port" "$multi_port" "$archive_port" "$tmp" >&3
fi
