#!/usr/bin/env bash
# Validate run-scoped TokenReview against a disposable, node-free API server.
set -euo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$root"
scratch=$(mktemp -d "$root/.ownership-token.XXXXXXXX")
container="ownership-token-${scratch##*.}"
docker_local() {
  env -u DOCKER_HOST -u DOCKER_CONTEXT -u DOCKER_TLS -u DOCKER_TLS_VERIFY -u DOCKER_CERT_PATH \
    docker --host=unix:///var/run/docker.sock "$@"
}
cleanup() {
  docker_local stop "$container" >/dev/null 2>&1 || true
  # Only the temporary test binary is stored here. Cluster credentials use tmpfs.
  rm -f "$scratch/server.test"
  rmdir "$scratch"
}
trap cleanup EXIT
CGO_ENABLED=1 go test -mod=readonly -p 2 -c \
  -ldflags='-linkmode external -extldflags "-static" -s -w' \
  -o "$scratch/server.test" ./backend/src/apiserver/server
docker_local run --detach --rm --privileged --name "$container" --log-driver none \
  --tmpfs /etc/rancher --tmpfs /var/lib/rancher --tmpfs /run \
  --mount "type=bind,src=$scratch,dst=/checks,readonly" \
  rancher/k3s:v1.34.3-k3s1@sha256:71abd3a56f57884c62732e0e0d87606052cb5f8555b7db7e8e33c04570b8175c \
  server --disable-agent --disable traefik --disable servicelb \
  --disable metrics-server --disable local-storage --disable coredns \
  --write-kubeconfig-mode 600 >/dev/null
ready=false
for attempt in {1..60}; do
  if docker_local exec "$container" kubectl --kubeconfig=/etc/rancher/k3s/k3s.yaml get --raw /readyz >/dev/null 2>&1; then
    ready=true
    break
  fi
  sleep 2
done
if [[ "$ready" != true ]]; then
  echo "Disposable Kubernetes API did not become ready" >&2
  exit 1
fi
docker_local exec \
  -e KFP_LIVE_PROJECTED_TOKEN_KUBECONFIG=/etc/rancher/k3s/k3s.yaml \
  -e KFP_LIVE_PROJECTED_TOKEN_SOURCE=tokenrequest -e GODEBUG=netdns=go \
  "$container" /checks/server.test \
  -test.run '^TestOwnershipReadsWithLiveProjectedToken$' -test.count=3 -test.v -test.timeout=4m
