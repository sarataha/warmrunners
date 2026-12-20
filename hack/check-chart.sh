#!/usr/bin/env bash
# Compare what Helm installs to controller-gen's actual schema and permissions.
set -euo pipefail
cd "$(dirname "$0")/.."
chart=dist/chart
helm lint "$chart"

compare_section() {
  local key=$1 manifest=$2 template=$3 expected actual
  # Command substitution removes trailing newlines, which vary by Helm version.
  expected=$(sed -n "/^${key}:/,\$p" "$manifest")
  actual=$(helm template check "$chart" --show-only "$template" | sed -n "/^${key}:/,\$p")
  [[ -n "$expected" ]] || { echo "Missing $key in $manifest" >&2; return 1; }
  diff -u <(printf '%s\n' "$expected") <(printf '%s\n' "$actual")
}

for crd in config/crd/bases/*.yaml; do
  compare_section spec "$crd" "templates/crd/${crd##*/}"
done
compare_section rules config/rbac/role.yaml templates/rbac/role.yaml
