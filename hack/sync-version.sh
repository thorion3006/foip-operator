#!/usr/bin/env bash
# Write VERSION (or $1) into every versioned file.
set -euo pipefail
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
NEW="${1:-$(tr -d '[:space:]' < "$ROOT/VERSION")}"
NEW="${NEW#v}"
[[ -n "$NEW" ]] || { echo "usage: $0 <version>" >&2; exit 1; }
printf '%s\n' "$NEW" > "$ROOT/VERSION"
sed -i -E "s/^version: .+$/version: $NEW/; s/^appVersion: .+$/appVersion: $NEW/" "$ROOT/charts/foip-operator/Chart.yaml"
sed -i -E "s#(releases/tag/v)[0-9][0-9.]*#\1$NEW#g; s#(--version )[0-9][0-9.]*#\1$NEW#g" "$ROOT/README.md"
