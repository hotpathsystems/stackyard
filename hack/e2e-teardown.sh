#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
kind delete cluster --name "${E2E_CLUSTER:-stackyard-e2e}"
rm -f bin/e2e.kubeconfig
