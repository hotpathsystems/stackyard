#!/usr/bin/env bash
# Chart checks: lint, golden render of the defaults, and behaviour greps.
#   hack/helm-test.sh            run the checks
#   hack/helm-test.sh -update    refresh the golden file (make helm-golden)
set -euo pipefail
cd "$(dirname "$0")/.."

CHART=deploy/helm/stackyard
GOLDEN=$CHART/testdata/default.golden.yaml
KV=1.34.0
DIGEST=sha256:$(printf 'a%.0s' {1..64})

tpl() { helm template stackyard "$CHART" -n stackyard-system --kube-version "$KV" "$@"; }

# notes renders NOTES.txt (helm template does not show it) via a scratch copy.
SCRATCH=$(mktemp -d)
trap 'rm -rf "$SCRATCH"' EXIT
notes() {
  rm -rf "$SCRATCH/chart"
  cp -r "$CHART" "$SCRATCH/chart"
  mv "$SCRATCH/chart/templates/NOTES.txt" "$SCRATCH/chart/templates/notes.txt"
  helm template stackyard "$SCRATCH/chart" -n stackyard-system --kube-version "$KV" --debug "$@" 2>&1 || true # --debug prints the text although it is not valid YAML
}

if [ "${1:-}" = "-update" ]; then
  tpl >"$GOLDEN"
  echo "wrote $GOLDEN"
  exit 0
fi

fail=0
check() { # check <description> <command...>
  local d=$1
  shift
  if "$@" >/dev/null 2>&1; then echo "ok   $d"; else echo "FAIL $d"; fail=1; fi
}
has() { grep -q -- "$1"; }      # has <pattern> <<< text
lacks() { ! grep -q -- "$1"; }
nocmd() { ! "$@"; }

helm lint "$CHART" --strict --kube-version "$KV" >/dev/null
echo "ok   helm lint --strict"

if tpl | diff -u "$GOLDEN" - >/dev/null; then echo "ok   golden default render"; else
  echo "FAIL golden default render (make helm-golden to refresh):"
  tpl | diff -u "$GOLDEN" - | head -40 || true
  fail=1
fi

out=$(tpl)
check "default: 4 CRDs, each keep-annotated" test "$(grep -c '^kind: CustomResourceDefinition' <<<"$out")" = 4 -a "$(grep -c 'helm.sh/resource-policy: keep' <<<"$out")" = 4
check "default: image tag v<appVersion>" has 'image: "ghcr.io/jacobbrewer1/stackyard:v0.1.0"' <<<"$out"
check "default: both VAPs match the manager SA" test "$(grep -c "endsWith(':stackyard-manager')" <<<"$out")" = 2
check "default: no token mount" lacks github-token-file <<<"$out"

out=$(tpl --set image.tag=foo --set image.digest="$DIGEST")
check "digest overrides tag" has "image: \"ghcr.io/jacobbrewer1/stackyard@$DIGEST\"" <<<"$out"
check "digest overrides tag (no :foo)" lacks ':foo' <<<"$out"

out=$(tpl --set image.tag=foo)
check "tag used without digest" has 'stackyard:foo"' <<<"$out"

out=$(tpl --set crds.install=false)
check "crds.install=false drops CRDs" lacks CustomResourceDefinition <<<"$out"

out=$(tpl --set policies.install=false)
check "policies.install=false drops VAPs" lacks ValidatingAdmissionPolicy <<<"$out"

out=$(helm template stackyard "$CHART" -n other-ns --kube-version "$KV" --set serviceAccount.name=mgr)
check "SA name reaches the VAPs" has "endsWith(':mgr')" <<<"$out"
check "namespace reaches the lease Role" has 'namespace: other-ns' <<<"$out"
check "namespace and SA name reach the binding" has 'name: mgr' <<<"$out"

out=$(tpl --set github.tokenSecret=gh-token --set registry.authSecret=reg-auth)
check "tokenSecret mounts the token" has 'secretName: gh-token' <<<"$out"
check "tokenSecret sets the flag" has '--github-token-file=/var/run/stackyard/github/token' <<<"$out"
check "authSecret sets the flag" has '--registry-auth-file=/var/run/stackyard/registry/config.json' <<<"$out"

out=$(tpl --set 'registry.allowedRegistries={ghcr.io,example.com}' --set maxEnvironments=7 --set leaderElection.enabled=false --set goMemLimit=)
check "allowedRegistries joined" has '--allowed-registries=ghcr.io,example.com' <<<"$out"
check "maxEnvironments flag" has '--max-environments=7' <<<"$out"
check "leaderElection=false drops the flag" lacks '--leader-elect' <<<"$out"
check "empty goMemLimit drops GOMEMLIMIT" lacks GOMEMLIMIT <<<"$out"

check "replicas=2 without leader election is refused" nocmd tpl --set replicas=2 --set leaderElection.enabled=false
check "replicas=2 with leader election renders" tpl --set replicas=2
check "malformed digest rejected by schema" nocmd tpl --set image.digest=sha256:xyz
check "unknown value rejected by schema" nocmd tpl --set nonsense=1

check "extraArgs cannot enable insecure github" nocmd tpl --set 'extraArgs={--allow-insecure-github}'
for bad in https://ghcr.io ghcr.io/path 10.0.0.1 '[::1]' 'a b'; do
  check "registry '$bad' rejected by schema" nocmd tpl --set "registry.allowedRegistries={$bad}"
done
check "registry host:port accepted" tpl --set 'registry.allowedRegistries={registry.local:5000}'

check "default notes: no warnings" lacks WARNING <<<"$(notes)"
out=$(tpl)
check "default: leases are a namespaced Role" has 'kind: Role$' <<<"$out"
check "default: lease Role in release namespace" has 'name: stackyard-manager-leader-election' <<<"$out"
check "default: no cluster-wide lease rule" test "$(awk '/^kind: ClusterRole$/{c=1} /^kind: /&&!/ClusterRole$/{c=0} c&&/leases/' <<<"$out" | wc -l)" = 0
check "default: runAsGroup set" has 'runAsGroup: 65532' <<<"$out"
check "default: metrics reader ClusterRole" has 'name: stackyard-metrics-reader' <<<"$out"
check "metrics.readerClusterRole=false drops it" lacks stackyard-metrics-reader <<<"$(tpl --set metrics.readerClusterRole=false)"
check "allowInsecure warns" has 'WARNING: github.allowInsecure' <<<"$(notes --set github.allowInsecure=true)"
check "custom registries warn" has 'WARNING: registry.allowedRegistries' <<<"$(notes --set 'registry.allowedRegistries={example.com}')"
check "VAPs match the SA in any namespace" has "endsWith(':stackyard-manager')" <<<"$out"
check "args are quoted" has '"--max-environments=400"' <<<"$out"

exit $fail
