#!/usr/bin/env bash
# Compare what Helm installs to controller-gen's actual schema and permissions.
set -euo pipefail
cd "$(dirname "$0")/.."
chart=dist/chart
helm lint "$chart"
for crd in config/crd/bases/*.yaml; do
  diff -u <(sed -n '/^spec:/,$p' "$crd") \
    <(helm template check "$chart" --show-only "templates/crd/${crd##*/}" | sed -n '/^spec:/,$p')
done
diff -u <(sed -n '/^rules:/,$p' config/rbac/role.yaml) \
  <(helm template check "$chart" --show-only templates/rbac/role.yaml | sed -n '/^rules:/,$p')
