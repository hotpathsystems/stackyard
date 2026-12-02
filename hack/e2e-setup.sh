#!/usr/bin/env bash
# Creates the kind cluster the e2e suite runs against and installs stackyard
# plus a fake GitHub into it, through hack/quickstart.sh (the documented
# quickstart, so CI exercises what the README tells users to run). The
# kubeconfig is written to bin/e2e.kubeconfig (your own kubeconfig is not
# touched). NetworkPolicy is enforced by kindnet, which ships in kind's default
# node image; the suite itself proves it.
set -euo pipefail
cd "$(dirname "$0")/.."

mkdir -p bin
export STACKYARD_CLUSTER=${E2E_CLUSTER:-stackyard-e2e}
export KUBECONFIG=${E2E_KUBECONFIG:-$PWD/bin/e2e.kubeconfig}
export STACKYARD_EXAMPLES=0 # the suite creates its own Systems and Environments
hack/quickstart.sh

# CloudNativePG (pinned) and the shared 1-instance cluster the postgres
# DependencyClass uses, plus the Role the admin grants the manager there.
CNPG_VERSION=${CNPG_VERSION:-1.30.2}
kubectl apply --server-side -f "https://github.com/cloudnative-pg/cloudnative-pg/releases/download/v${CNPG_VERSION}/cnpg-${CNPG_VERSION}.yaml"
kubectl -n cnpg-system rollout status deploy/cnpg-controller-manager --timeout=300s
kubectl apply -f hack/e2e/cnpg-cluster.yaml
kubectl apply -f config/rbac/examples/cnpg-cluster-namespace.yaml
kubectl -n databases wait --for=condition=Ready cluster/shared-pg --timeout=600s
