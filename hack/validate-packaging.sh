#!/usr/bin/env bash
# Lint, render and package the chart and assert the security-relevant defaults.
set -euo pipefail
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
CHART="$ROOT/charts/foip-operator"
VERSION=$(tr -d '[:space:]' < "$ROOT/VERSION")
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
command -v helm >/dev/null || { echo "helm is required" >&2; exit 1; }

helm lint "$CHART"
helm template smoke "$CHART" -n foip-system > "$TMP/default.yaml"
for f in "$ROOT"/examples/helm/*.yaml; do
  helm template smoke "$CHART" -n foip-system -f "$f" > "$TMP/$(basename "$f")"
done
helm package "$CHART" --version "$VERSION" --app-version "$VERSION" --destination "$TMP" >/dev/null
test -s "$TMP/foip-operator-$VERSION.tgz"

has() { grep -Fq -- "$2" "$1" || { echo "Missing '$2' in $(basename "$1")" >&2; exit 1; }; }
hasnt() { ! grep -Fq -- "$2" "$1" || { echo "Unexpected '$2' in $(basename "$1")" >&2; exit 1; }; }
d="$TMP/default.yaml"
has "$d" "kind: DaemonSet"
has "$d" "replicas: 2"
has "$d" "minAvailable: 1"
has "$d" "readOnlyRootFilesystem: true"
has "$d" "allowPrivilegeEscalation: false"
# The controller is non-root; only the agent runs as uid 0.
awk '/^kind: Deployment$/,/^---/' "$d" | grep -q "runAsNonRoot: true" || { echo "controller must run as non-root" >&2; exit 1; }
has "$d" "add: [NET_ADMIN]"
hasnt "$d" "privileged: true"
hasnt "$d" "SYS_ADMIN"
# Secrets are readable only in the release namespace.
awk '/^kind: ClusterRole$/,/^---/' "$d" | grep -q secrets && { echo "ClusterRole grants secrets" >&2; exit 1; }
echo "Packaging checks passed"
