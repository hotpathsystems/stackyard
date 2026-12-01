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
check "default: both VAPs trust the release SA" test "$(grep -c "system:serviceaccount:stackyard-system:stackyard-manager'" <<<"$out")" = 2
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
check "namespace and SA name reach the VAPs" has "system:serviceaccount:other-ns:mgr'" <<<"$out"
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

exit $fail
