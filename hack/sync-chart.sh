#!/usr/bin/env bash
# Copies the generated CRDs, the manager/apply RBAC and the admission policies
# from config/ into the Helm chart (run by `task generate`, so
# `task verify-generate` catches drift). The chart files under templates/crds,
# templates/rbac and templates/policy are never edited by hand. Changes made on
# the way:
#   - CRDs: wrapped in `crds.install`, annotated helm.sh/resource-policy: keep
#     (they live in templates/, not crds/, so `helm upgrade` updates them).
#   - policies: the manager's ServiceAccount name becomes serviceAccount.name
#     (the policies match it in any namespace).
#   - leader-election Role: namespace and subject become the release namespace
#     and serviceAccount.name.
set -euo pipefail
cd "$(dirname "$0")/.."
T=deploy/helm/stackyard/templates
mkdir -p "$T/crds" "$T/rbac" "$T/policy"
rm -f "$T"/crds/*.yaml "$T"/rbac/*.yaml "$T"/policy/*.yaml

for f in config/crd/bases/*.yaml; do
  {
    echo '{{- if .Values.crds.install }}'
    # inject the annotation right under the controller-gen one
    awk '{print} /^    controller-gen.kubebuilder.io\/version:/ {print "    helm.sh/resource-policy: keep"}' "$f"
    echo '{{- end }}'
  } >"$T/crds/$(basename "$f")"
  grep -q 'helm.sh/resource-policy: keep' "$T/crds/$(basename "$f")" || { echo "sync-chart: annotation not injected into $f" >&2; exit 1; }
done

cp config/rbac/role.yaml "$T/rbac/manager-clusterrole.yaml"
cp config/rbac/env-apply-clusterrole.yaml "$T/rbac/env-apply-clusterrole.yaml"
cp config/rbac/env-rbac-clusterroles.yaml "$T/rbac/env-rbac-clusterroles.yaml"
# ChartPolicy's manager rights (unrestricted bind, ClusterRoleBinding writes) only
# exist together with the admission policies that confine them.
{
  echo '{{- if .Values.policies.install }}'
  cat config/rbac/chartpolicy-clusterrole.yaml
  echo '---'
  echo 'apiVersion: rbac.authorization.k8s.io/v1'
  echo 'kind: ClusterRoleBinding'
  echo 'metadata:'
  echo '  name: stackyard-manager-chartpolicy'
  echo '  labels:'
  echo '    {{- include "stackyard.labels" . | nindent 4 }}'
  echo 'roleRef:'
  echo '  apiGroup: rbac.authorization.k8s.io'
  echo '  kind: ClusterRole'
  echo '  name: stackyard-manager-chartpolicy'
  echo 'subjects:'
  echo '  - kind: ServiceAccount'
  echo '    name: {{ .Values.serviceAccount.name }}'
  echo '    namespace: {{ .Release.Namespace }}'
  echo '{{- end }}'
} >"$T/rbac/manager-chartpolicy.yaml"
{
  echo '{{- if .Values.metrics.readerClusterRole }}'
  cat config/rbac/metrics-reader-clusterrole.yaml
  echo '{{- end }}'
} >"$T/rbac/metrics-reader-clusterrole.yaml"
sed -e 's#namespace: stackyard-system#namespace: {{ .Release.Namespace }}#' -e 's#name: stackyard-manager$#name: {{ .Values.serviceAccount.name }}#' \
  config/rbac/leader-election-role.yaml >"$T/rbac/leader-election-role.yaml"

{
  echo '{{- if .Values.policies.install }}'
  sep=
  for f in manager-scope-vap rbac-vap preview-ingress-vap; do
    [ -z "$sep" ] || echo '---'
    sep=1
    sed -e "s#endsWith(':stackyard-manager')#endsWith(':{{ .Values.serviceAccount.name }}')#" \
      -e 's#namespace: stackyard-system#namespace: {{ .Release.Namespace }}#' "config/policy/$f.yaml"
  done
  # The preview Ingress policy's parameters (config/policy/preview-ingress-vap.yaml).
  echo '---'
  echo 'apiVersion: v1'
  echo 'kind: ConfigMap'
  echo 'metadata:'
  echo '  name: stackyard-preview'
  echo '  namespace: {{ .Release.Namespace }}'
  echo '  labels:'
  echo '    {{- include "stackyard.labels" . | nindent 4 }}'
  echo 'data:'
  echo '  domain: {{ .Values.preview.domain | quote }}'
  echo '  ingressClass: {{ .Values.preview.ingressClass | quote }}'
  echo '  ingressAnnotations: {{ join "," .Values.preview.ingressAnnotations | quote }}'
  echo '  {{- with .Values.preview.ingressAnnotationValues }}'
  echo '  ingressAnnotationValues: {{ include "stackyard.previewPins" . | quote }}'
  echo '  {{- end }}'
  echo '  {{- if .Values.preview.subdomains }}'
  echo '  subdomains: "true"'
  echo '  {{- end }}'
  echo '  {{- if .Values.preview.prefixes }}'
  echo '  prefixes: "true"'
  echo '  {{- end }}'
  echo '{{- end }}'
} >"$T/policy/manager-vaps.yaml"
grep -q 'Values.serviceAccount.name' "$T/policy/manager-vaps.yaml" || { echo "sync-chart: identity not templated" >&2; exit 1; }
grep -q 'name: stackyard-preview$' "$T/policy/manager-vaps.yaml" || { echo "sync-chart: preview params missing" >&2; exit 1; }
grep -q 'Release.Namespace' "$T/rbac/leader-election-role.yaml" || { echo "sync-chart: lease namespace not templated" >&2; exit 1; }
