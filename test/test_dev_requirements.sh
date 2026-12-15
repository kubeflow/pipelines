#!/usr/bin/env bash
# Check that both development tools resolve on every SDK unit-test interpreter.
set -euo pipefail

for version in 3.9 3.10 3.13; do
  for manifest in sdk/python/requirements-dev.txt kubernetes_platform/python/requirements-dev.txt; do
    echo "Python $version, $manifest"
    resolution=$(uv pip compile --python-version "$version" --no-header "$manifest")
    grep '^mypy==' <<< "$resolution"
    grep '^pre-commit==' <<< "$resolution"
  done
done
