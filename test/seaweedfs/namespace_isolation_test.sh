#!/bin/bash
# The helper reads disposable credentials. Never trace assignments or argv.
set +x
set -euo pipefail

echo "SeaweedFS Security Test - Namespace Isolation + KServe HeadBucket Check"

# Requires SeaweedFS >= 4.32 (PR #9792): older builds ignore the s3:prefix
# condition on ListBucket and leak cross-namespace listings.
#
# s3_helper.py exit codes: 0 = ALLOWED, 1 = DENIED, 2 = ERROR.
# An ERROR fails the check, so a broken environment cannot pass a deny check.
# This script runs ALL checks and reports each, so a single run shows the full
# picture instead of bailing on the first failure.

HELPER="test/seaweedfs/s3_helper.py"
ENDPOINT="http://localhost:8333"
BUCKET="mlpipeline"
SECRET="mlpipeline-minio-artifact"
CREDENTIAL_TIMEOUT_SECONDS="${CREDENTIAL_TIMEOUT_SECONDS:-300}"
CREDENTIAL_POLL_INTERVAL_SECONDS="${CREDENTIAL_POLL_INTERVAL_SECONDS:-5}"

port_forward_pid=""
declare -A created_profiles=()
cleanup() {
    [ -n "$port_forward_pid" ] && kill "$port_forward_pid" 2>/dev/null || true
    rm -rf "$PYTHON_ENVIRONMENT"
    if (( ${#created_profiles[@]} )); then
        kubectl delete profile "${!created_profiles[@]}" --ignore-not-found --timeout=180s
    fi
}

create_profile() {
    local name=$1 owner=$2 existing
    existing=$(kubectl get namespace "$name" --ignore-not-found -o name)
    if [[ -n "$existing" ]]; then
        echo "Error: refusing to reuse namespace $name"
        return 1
    fi
    kubectl create -f - <<EOF
apiVersion: kubeflow.org/v1
kind: Profile
metadata:
  name: $name
spec:
  owner:
    kind: User
    name: $owner
EOF
    created_profiles["$name"]=1
    kubectl wait --for=create "namespace/$name" --timeout=120s
}

credential_diagnostics() {
    local namespace=$1
    echo "----- credential reconciliation diagnostics for ${namespace} -----"
    kubectl get profile "$namespace" -o yaml 2>&1 || true
    kubectl get namespace "$namespace" --show-labels 2>&1 || true
    kubectl get events -n "$namespace" --sort-by=.lastTimestamp 2>&1 || true
}

wait_for_credentials() {
    local deadline=$((SECONDS + CREDENTIAL_TIMEOUT_SECONDS))
    local namespace missing sleep_seconds

    while (( SECONDS < deadline )); do
        missing=""
        for namespace in "$@"; do
            if ! kubectl get secret -n "$namespace" "$SECRET" >/dev/null 2>&1; then
                missing="${missing} ${namespace}"
            fi
        done

        if [ -z "$missing" ]; then
            echo "Credentials found in all test Profile namespaces."
            return 0
        fi

        echo "Waiting for${missing} credentials... ($((deadline - SECONDS))s remaining)"
        sleep_seconds=$CREDENTIAL_POLL_INTERVAL_SECONDS
        if (( sleep_seconds > deadline - SECONDS )); then
            sleep_seconds=$((deadline - SECONDS))
        fi
        if (( sleep_seconds > 0 )); then
            sleep "$sleep_seconds"
        fi
    done

    echo "Error: credentials were not created within ${CREDENTIAL_TIMEOUT_SECONDS}s"
    for namespace in "$@"; do
        if ! kubectl get secret -n "$namespace" "$SECRET" >/dev/null 2>&1; then
            credential_diagnostics "$namespace"
        fi
    done
    kubectl get pods -n kubeflow -l app=kubeflow-pipelines-profile-controller -o wide 2>&1 || true
    kubectl logs -n kubeflow deployment/kubeflow-pipelines-profile-controller \
        -c profile-controller --tail=200 2>&1 || true
    kubectl get events -n kubeflow --sort-by=.lastTimestamp 2>&1 | tail -100 || true
    return 1
}

# Compare the persisted access key ID with IAM metadata inside the controller.
# Never copy admin credentials out of the pod or try the retired key.
wait_for_only_key() {
    local namespace=$1 expected=$2 deadline=$((SECONDS + CREDENTIAL_TIMEOUT_SECONDS))
    while (( SECONDS < deadline )); do
        if printf '%s' "$expected" | kubectl exec -i -n kubeflow --request-timeout=20s \
            deployment/kubeflow-pipelines-profile-controller -c profile-controller -- \
            python -c '
import base64
import sys

sys.path.insert(0, "/hooks")
from sync import iam

name = sys.argv[1]
expected = base64.b64decode(sys.stdin.read(), validate=True).decode("ascii")
page = iam.list_access_keys(UserName=name)
keys = page["AccessKeyMetadata"]
ok = (not page.get("IsTruncated") and len(keys) == 1
      and keys[0]["UserName"] == name and keys[0]["Status"] == "Active"
      and keys[0]["AccessKeyId"] == expected)
sys.exit(0 if ok else 1)
' "$namespace"; then
            return 0
        fi
        sleep "$CREDENTIAL_POLL_INTERVAL_SECONDS"
    done
    echo "Error: IAM did not converge to the single active key in the $namespace Secret"
    return 1
}

verify_profile_recreation() {
    local name=test-profile-1 old_uid new_uid old_key new_key
    old_uid=$(kubectl get namespace "$name" -o jsonpath='{.metadata.uid}')
    old_key=$(kubectl get secret -n "$name" "$SECRET" -o jsonpath='{.data.accesskey}')
    [[ -n "$old_uid" && -n "$old_key" ]] || return 1
    wait_for_only_key "$name" "$old_key"

    kubectl delete profile "$name" --timeout=180s
    unset 'created_profiles[$name]'
    kubectl wait --for=delete "namespace/$name" --timeout=180s
    create_profile "$name" test-user-1@example.com
    wait_for_credentials "$name"

    new_uid=$(kubectl get namespace "$name" -o jsonpath='{.metadata.uid}')
    new_key=$(kubectl get secret -n "$name" "$SECRET" -o jsonpath='{.data.accesskey}')
    if [[ -z "$new_uid" || "$new_uid" == "$old_uid" || -z "$new_key" || "$new_key" == "$old_key" ]]; then
        echo "Error: expected a new namespace UID and a new storage key"
        return 1
    fi
    wait_for_only_key "$name" "$new_key"
    echo "PASS: recreated namespace has a new UID and only its replacement key remains active in IAM"
}

# Run the helper as the given namespace.
# Usage: run_as <namespace> <operation> [helper args...]
run_as() {
    local namespace=$1; shift
    local access_key secret_key
    access_key=$(kubectl get secret -n "$namespace" "$SECRET" -o jsonpath='{.data.accesskey}' | base64 -d)
    secret_key=$(kubectl get secret -n "$namespace" "$SECRET" -o jsonpath='{.data.secretkey}' | base64 -d)
    "${PYTHON[@]}" "$HELPER" "$1" \
        --access-key "$access_key" --secret-key "$secret_key" \
        --endpoint-url "$ENDPOINT" --bucket "$BUCKET" "${@:2}"
}

start_port_forward() {
    local pod
    pod=$(kubectl get pod -n kubeflow -l app=seaweedfs -o jsonpath='{.items[0].metadata.name}')
    kubectl port-forward -n kubeflow "pod/$pod" 8333:8333 >/dev/null 2>&1 &
    port_forward_pid=$!
    sleep 3
}

failures=0

# check <description> <expected: allow|deny> <run_as args...>
check() {
    local desc=$1 expect=$2; shift 2
    local result status=0
    run_as "$@" || status=$?
    case "$status" in
        0) result=allow ;;
        1) result=deny ;;
        *)
            echo "FAIL [error, exit status $status]: $desc"
            failures=$((failures + 1))
            return
            ;;
    esac
    if [ "$result" = "$expect" ]; then
        echo "PASS [$result]: $desc"
    else
        echo "FAIL [got $result, wanted $expect]: $desc"
        failures=$((failures + 1))
    fi
}

main() {
    for cmd in kubectl python3; do
        command -v "$cmd" >/dev/null || { echo "Error: $cmd is required"; exit 1; }
    done
    # Run the helper in its own virtual environment, so packages left in the user
    # site-packages of a persistent runner cannot break or influence the test. If
    # the venv module is unavailable, ignore the user site-packages and rely on the
    # system boto3 instead.
    PYTHON_ENVIRONMENT=$(mktemp -d)
    if python3 -m venv "$PYTHON_ENVIRONMENT" >/dev/null 2>&1; then
        "$PYTHON_ENVIRONMENT/bin/python" -m pip install --quiet boto3
        PYTHON=("$PYTHON_ENVIRONMENT/bin/python")
    else
        PYTHON=(python3 -s)
    fi
    "${PYTHON[@]}" -c "import boto3" || { echo "Error: boto3 cannot be imported"; exit 1; }
    trap cleanup EXIT

    create_profile test-profile-1 test-user-1@example.com
    create_profile test-profile-2 test-user-2@example.com
    echo "Waiting for profile controller to create credentials..."
    wait_for_credentials test-profile-1 test-profile-2
    start_port_forward

    # Seed one file in each namespace's own prefix (best-effort).
    run_as test-profile-1 upload --key "private-artifacts/test-profile-1/test-file.txt" --content "file for test-profile-1" || true
    run_as test-profile-2 upload --key "private-artifacts/test-profile-2/test-file.txt" --content "file for test-profile-2" || true

    # KServe support: bucket existence probe MUST be allowed.
    check "HeadBucket (KServe storage-initializer probe)" allow \
        test-profile-1 headbucket

    # Positive: a namespace MUST access its own data.
    check "own-namespace download" allow \
        test-profile-1 download --key "private-artifacts/test-profile-1/test-file.txt"
    check "own-namespace prefix list" allow \
        test-profile-1 list --prefix "private-artifacts/test-profile-1/"

    # Top-level delimited browse MUST be allowed without listing nested keys.
    check "top-level delimited browse" allow \
        test-profile-2 list --prefix "" --delimiter "/"
    check "top-level delimited browse without explicit prefix" allow \
        test-profile-2 list --no-prefix --delimiter "/"

    # Negative: cross-namespace object read MUST be denied.
    check "cross-namespace download" deny \
        test-profile-2 download --key "private-artifacts/test-profile-1/test-file.txt"

    # Negative: copying FROM another namespace's private object MUST be denied
    # (CopyObject requires GetObject on the source, which is not granted cross-tenant).
    check "cross-namespace copy source" deny \
        test-profile-2 copy \
        --key "private-artifacts/test-profile-2/stolen.txt" \
        --source-key "private-artifacts/test-profile-1/test-file.txt"

    # Positive: a namespace MUST be able to delete its own objects.
    check "own-namespace delete" allow \
        test-profile-1 delete --key "private-artifacts/test-profile-1/test-file.txt"

    # Negative: deleting another namespace's private object MUST be denied.
    check "cross-namespace delete" deny \
        test-profile-2 delete --key "private-artifacts/test-profile-1/test-file.txt"

    # Negative: deep cross-namespace prefix listing MUST be denied.
    check "cross-namespace deep prefix list" deny \
        test-profile-2 list --prefix "private-artifacts/test-profile-1/"
    check "cross-namespace delimited prefix list" deny \
        test-profile-2 list --prefix "private-artifacts/test-profile-1/" --delimiter "/"

    # Negative: flat (no-delimiter) bucket-wide listing MUST be denied,
    # since it would enumerate every namespace's object keys.
    check "flat empty-prefix list (no delimiter)" deny \
        test-profile-2 list --prefix ""
    check "flat no-prefix list (no delimiter)" deny \
        test-profile-2 list --no-prefix

    verify_profile_recreation
    check "recreated profile upload" allow \
        test-profile-1 upload --key "private-artifacts/test-profile-1/new.txt" --content "after recreation"
    check "recreated profile download" allow \
        test-profile-1 download --key "private-artifacts/test-profile-1/new.txt"
    check "unrelated profile still reads its own artifact" allow \
        test-profile-2 download --key "private-artifacts/test-profile-2/test-file.txt"

    if [ "$failures" -eq 0 ]; then
        echo "ALL PASS: HeadBucket works, own access works, top-level browse works, deep/flat cross-namespace listing is blocked"
    else
        echo "$failures CHECK(S) FAILED"
        exit 1
    fi
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
    main
fi
