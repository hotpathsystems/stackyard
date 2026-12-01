#!/usr/bin/env bash
# Copies the generated CRDs, the manager/apply RBAC and the admission policies
# from config/ into the Helm chart (run by `make generate`, so
# `make verify-generate` catches drift). The chart files under templates/crds,
# templates/rbac and templates/policy are never edited by hand. Changes made on
# the way:
#   - CRDs: wrapped in `crds.install`, annotated helm.sh/resource-policy: keep
#     (they live in templates/, not crds/, so `helm upgrade` updates them).
#   - policies: the manager's identity becomes the release namespace and
#     serviceAccount.name instead of the stackyard-system literal.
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

{
  echo '{{- if .Values.policies.install }}'
  sed "s#system:serviceaccount:stackyard-system:stackyard-manager#system:serviceaccount:{{ .Release.Namespace }}:{{ .Values.serviceAccount.name }}#" config/policy/manager-scope-vap.yaml
  echo '{{- end }}'
} >"$T/policy/manager-vaps.yaml"
grep -q 'Release.Namespace' "$T/policy/manager-vaps.yaml" || { echo "sync-chart: identity not templated" >&2; exit 1; }
