#!/usr/bin/env bash
# Quickstart, and the install path the e2e suite uses: a kind cluster, the
# locally built manager installed from the Helm chart, a fake GitHub that serves
# examples/ as repos, and (unless STACKYARD_EXAMPLES=0) the examples/shop
# Environment in namespace shop-demo.
#
# Needs: docker, kind, kubectl, helm. Re-running is safe.
#   STACKYARD_CLUSTER   kind cluster name        (default stackyard-quickstart)
#   KUBECONFIG          where kind writes access (default: kind's own default)
#   STACKYARD_EXAMPLES  0 = skip the example     (default 1)
set -euo pipefail
cd "$(dirname "$0")/.."

CLUSTER=${STACKYARD_CLUSTER:-stackyard-quickstart}
NS=stackyard-system
for tool in docker kind kubectl helm; do
  command -v "$tool" >/dev/null || { echo "quickstart: $tool is required" >&2; exit 1; }
done

# Not `kind get clusters | grep -q`: grep exits at the first match, kind gets
# SIGPIPE, and under pipefail an existing cluster reads as missing. Captured
# first so a failing `kind get clusters` stops here with its own error.
clusters=$(kind get clusters)
if ! grep -qx "$CLUSTER" <<<"$clusters"; then
  kind create cluster --name "$CLUSTER" --wait 120s
else
  kind export kubeconfig --name "$CLUSTER"
fi

docker build -t stackyard-manager:dev .
docker build -t stackyard-fakegithub:dev -f test/e2e/fakegithub/Dockerfile .
kind load docker-image --name "$CLUSTER" stackyard-manager:dev stackyard-fakegithub:dev

# Local image, and a fake GitHub (plain http, so --allow-insecure-github).
kubectl create ns "$NS" --dry-run=client -o yaml | kubectl apply -f -
kubectl label ns "$NS" pod-security.kubernetes.io/enforce=restricted --overwrite
helm upgrade --install stackyard deploy/helm/stackyard -n "$NS" \
  --set image.repository=stackyard-manager --set image.tag=dev \
  --set github.apiUrl=http://fakegithub.$NS.svc --set github.allowInsecure=true
kubectl apply -f test/e2e/fakegithub/deploy.yaml
# Re-created pods must pick up a rebuilt :dev image.
kubectl -n "$NS" rollout restart deploy/stackyard-manager deploy/fakegithub
kubectl -n "$NS" rollout status deploy/fakegithub deploy/stackyard-manager --timeout=180s

if [ "${STACKYARD_EXAMPLES:-1}" != 0 ]; then
  kubectl create ns shop-demo --dry-run=client -o yaml | kubectl apply -f -
  kubectl -n shop-demo apply -f examples/shop/system.yaml -f examples/shop/environment.yaml
  kubectl -n shop-demo wait --for=condition=Ready environment/alice-shop --timeout=300s
  kubectl get environments -A
fi
