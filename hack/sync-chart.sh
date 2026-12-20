#!/usr/bin/env bash
# Run after make manifests. Keep Helm ownership metadata and feature flags.
set -euo pipefail
cd "$(dirname "$0")/.."
for crd in config/crd/bases/*.yaml; do
  {
    cat <<'HEADER'
{{- if .Values.crd.enable }}
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  labels:
    {{- include "chart.labels" . | nindent 4 }}
  annotations:
    {{- if .Values.crd.keep }}
    "helm.sh/resource-policy": keep
    {{- end }}
HEADER
    sed -n '/^    controller-gen.kubebuilder.io\/version:/,$p' "$crd"
    echo '{{- end -}}'
  } > "dist/chart/templates/crd/${crd##*/}"
done
{
  cat <<'HEADER'
{{- if .Values.rbac.enable }}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  labels:
    {{- include "chart.labels" . | nindent 4 }}
  name: warmrunners-manager-role
HEADER
  sed -n '/^rules:/,$p' config/rbac/role.yaml
  echo '{{- end -}}'
} > dist/chart/templates/rbac/role.yaml
