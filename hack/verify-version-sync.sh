#!/usr/bin/env bash
set -euo pipefail
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
VERSION=$(tr -d '[:space:]' < "$ROOT/VERSION")
check() { grep -Fq -- "$2" "$1" || { echo "Missing '$2' in $1 (run make sync-version)" >&2; exit 1; }; }
check "$ROOT/charts/foip-operator/Chart.yaml" "version: $VERSION"
check "$ROOT/charts/foip-operator/Chart.yaml" "appVersion: $VERSION"
check "$ROOT/README.md" "releases/tag/v$VERSION"
check "$ROOT/README.md" "--version $VERSION"
echo "Version sync checks passed"
