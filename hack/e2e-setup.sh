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

kubectl apply --server-side -f config/crd/bases
kubectl apply -f config/rbac/role.yaml -f config/rbac/env-apply-clusterrole.yaml -f config/policy
sed 's#--github-api-url=https://api.github.com#--github-api-url=http://fakegithub.stackyard-system.svc#' config/manager/manager.yaml | kubectl apply -f -
kubectl apply -f test/e2e/fakegithub/deploy.yaml
# Re-created pods must pick up a rebuilt :dev image.
kubectl -n stackyard-system rollout restart deploy/stackyard-manager deploy/fakegithub
kubectl -n stackyard-system rollout status deploy/fakegithub deploy/stackyard-manager --timeout=180s
