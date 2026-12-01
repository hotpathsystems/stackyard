#!/usr/bin/env bash
# Creates the kind cluster the e2e suite runs against and installs stackyard
# plus a fake GitHub into it. The kubeconfig is written to bin/e2e.kubeconfig
# (your own kubeconfig is not touched). NetworkPolicy is enforced by kindnet,
# which ships in kind's default node image; the suite itself proves it.
set -euo pipefail
cd "$(dirname "$0")/.."

CLUSTER=${E2E_CLUSTER:-stackyard-e2e}
export KUBECONFIG=${E2E_KUBECONFIG:-$PWD/bin/e2e.kubeconfig}
mkdir -p bin

if ! kind get clusters | grep -qx "$CLUSTER"; then
  kind create cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG" --wait 120s
else
  kind export kubeconfig --name "$CLUSTER" --kubeconfig "$KUBECONFIG"
fi

docker build -t stackyard-manager:dev .
docker build -t stackyard-fakegithub:dev -f test/e2e/fakegithub/Dockerfile .
kind load docker-image --name "$CLUSTER" stackyard-manager:dev stackyard-fakegithub:dev

kubectl apply --server-side -k config/e2e
kubectl apply -f test/e2e/fakegithub/deploy.yaml
# Re-created pods must pick up a rebuilt :dev image.
kubectl -n stackyard-system rollout restart deploy/stackyard-manager deploy/fakegithub
kubectl -n stackyard-system rollout status deploy/fakegithub deploy/stackyard-manager --timeout=180s

# CloudNativePG (pinned) and the shared 1-instance cluster the postgres
# DependencyClass uses, plus the Role the admin grants the manager there.
CNPG_VERSION=${CNPG_VERSION:-1.30.2}
kubectl apply --server-side -f "https://github.com/cloudnative-pg/cloudnative-pg/releases/download/v${CNPG_VERSION}/cnpg-${CNPG_VERSION}.yaml"
kubectl -n cnpg-system rollout status deploy/cnpg-controller-manager --timeout=300s
kubectl apply -f hack/e2e/cnpg-cluster.yaml
kubectl apply -f config/rbac/examples/cnpg-cluster-namespace.yaml
kubectl -n databases wait --for=condition=Ready cluster/shared-pg --timeout=600s
