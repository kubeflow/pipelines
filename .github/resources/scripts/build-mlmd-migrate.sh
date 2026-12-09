#!/usr/bin/env bash
# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

binary="${1:?expected the output binary path}"
evidence="${2:?expected an evidence directory}"
mkdir -p "$(dirname "$binary")" "$evidence"
CGO_ENABLED=0 go build -buildvcs=true -mod=readonly -tags= -o "$binary" ./backend/src/apiserver/migration/mlmd/cmd/mlmd-migrate

status=0
"$binary" --check-release-eligibility > "$evidence/cli-hold.log" 2>&1 || status=$?
if [[ "$status" != 1 ]] || ! grep -Fq 'production MLMD migration is disabled' "$evidence/cli-hold.log"; then
  echo 'Expected the release CLI to report the production migration hold' >&2
  cat "$evidence/cli-hold.log" >&2
  exit 1
fi

status=0
env -u KFP_MLMD_MYSQL_DSN "$binary" validate > "$evidence/cli-preflight.log" 2>&1 || status=$?
if [[ "$status" != 1 ]] || ! grep -Fq 'KFP_MLMD_MYSQL_DSN is required' "$evidence/cli-preflight.log"; then
  echo 'Expected the release CLI to accept read-only validation and check its inputs' >&2
  cat "$evidence/cli-preflight.log" >&2
  exit 1
fi
