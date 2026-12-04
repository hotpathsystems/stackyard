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

# Preview Ingress on, with subdomains and prefixes. No real ingress controller: the suite
# stands in for one with a probe pod labelled like it in ingress-e2e.
kubectl create ns ingress-e2e --dry-run=client -o yaml | kubectl apply -f -
kubectl label ns ingress-e2e pod-security.kubernetes.io/enforce=restricted --overwrite
helm upgrade stackyard deploy/helm/stackyard -n stackyard-system --reuse-values \
  --set preview.domain=preview.e2e.test --set preview.ingressClass=e2e \
  --set preview.controllerNamespace=ingress-e2e --set preview.controllerPodLabels.app=fake-ingress \
  --set preview.subdomains=true --set preview.prefixes=true
kubectl -n stackyard-system rollout status deploy/stackyard-manager --timeout=180s

# external-secrets (pinned chart, CRDs included) with a fake-provider
# ClusterSecretStore, and the Traefik CRDs only (no controller): the targets of
# the custom-kinds presets in examples/chartpolicy.
ESO_VERSION=${ESO_VERSION:-2.15.0}
TRAEFIK_CRDS_VERSION=${TRAEFIK_CRDS_VERSION:-1.18.0}
helm upgrade --install external-secrets external-secrets --repo https://charts.external-secrets.io \
  --version "$ESO_VERSION" -n external-secrets --create-namespace --wait --timeout 5m
# (helm template + server-side apply: the CRDs are too big for a Helm release Secret.)
helm template traefik-crds traefik-crds --repo https://traefik.github.io/charts \
  --version "$TRAEFIK_CRDS_VERSION" | kubectl apply --server-side -f -
kubectl wait --for=condition=Established crd --all --timeout=60s
kubectl apply -f hack/e2e/eso-store.yaml
kubectl wait --for=condition=Ready clustersecretstore/pr-envs --timeout=120s
