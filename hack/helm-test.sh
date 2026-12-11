#!/usr/bin/env bash
# Chart checks: lint, golden render of the defaults, and behaviour greps.
#   hack/helm-test.sh            run the checks
#   hack/helm-test.sh -update    refresh the golden file (task helm-golden)
set -euo pipefail
cd "$(dirname "$0")/.."

CHART=deploy/helm/stackyard
GOLDEN=$CHART/testdata/default.golden.yaml
KV=1.34.0
DIGEST=sha256:$(printf 'a%.0s' {1..64})

tpl() { helm template stackyard "$CHART" -n stackyard-system --kube-version "$KV" "$@"; }

# notes renders NOTES.txt (helm template does not show it) by including it in
# a ConfigMap of a scratch copy of the chart. A helm failure fails the script
# (call it in an assignment: n=$(notes ...)), and the caller asserts a known
# marker so an empty result cannot pass as "no warnings".
SCRATCH=$(mktemp -d)
trap 'rm -rf "$SCRATCH"' EXIT
# Pin helm to the SDK version in go.mod: render output and schema error text
# differ between helm releases, so an unpinned helm breaks the golden file.
GOBIN="$SCRATCH/bin" go install "helm.sh/helm/v4/cmd/helm@$(go list -m -f '{{.Version}}' helm.sh/helm/v4)"
PATH="$SCRATCH/bin:$PATH"
notes() {
  rm -rf "$SCRATCH/chart"
  cp -r "$CHART" "$SCRATCH/chart"
  printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: notes\ndata:\n  notes: |\n{{ include (print $.Template.BasePath "/NOTES.txt") . | indent 4 }}\n' >"$SCRATCH/chart/templates/zz-notes.yaml"
  helm template stackyard "$SCRATCH/chart" -n stackyard-system --kube-version "$KV" "$@"
}

default=$(tpl) # the default render, used by the golden file and the default checks

if [ "${1:-}" = "-update" ]; then
  printf '%s\n' "$default" >"$GOLDEN"
  echo "wrote $GOLDEN"
  exit 0
fi

fail=0
check() { # check <description> <command...>
  local d=$1
  shift
  if "$@" >/dev/null 2>&1; then echo "ok   $d"; else echo "FAIL $d"; fail=1; fi
}
has() { grep -q -- "$1"; } # has <pattern> <<< text
# lacks fails on empty input: a render that produced nothing must not pass as "does not contain X".
lacks() {
  local in
  in=$(cat)
  [ -n "$in" ] && ! grep -q -- "$1" <<<"$in"
}
# refused <description> <expected error text> <helm args...>: helm must fail AND say why,
# so a helm crash, a missing binary or a typo cannot pass as "refused".
refused() {
  local d=$1 want=$2 out rc=0
  shift 2
  out=$(tpl "$@" 2>&1) || rc=$?
  if [ "$rc" -ne 0 ] && grep -qF -- "$want" <<<"$out"; then echo "ok   $d"; else
    echo "FAIL $d (exit $rc, wanted the error: $want)"
    head -5 <<<"$out"
    fail=1
  fi
}

helm lint "$CHART" --strict --kube-version "$KV" >/dev/null
echo "ok   helm lint --strict"

if diff -u "$GOLDEN" <(printf '%s\n' "$default") >/dev/null; then echo "ok   golden default render"; else
  echo "FAIL golden default render (task helm-golden to refresh):"
  diff -u "$GOLDEN" <(printf '%s\n' "$default") | head -40 || true
  fail=1
fi

out=$default
check "default: 5 CRDs, each keep-annotated" test "$(grep -c '^kind: CustomResourceDefinition' <<<"$out")" = 5 -a "$(grep -c 'helm.sh/resource-policy: keep' <<<"$out")" = 5
check "default: ChartPolicy CRD" has 'name: chartpolicies.stackyard.dev' <<<"$out"
check "default: ChartPolicy RBAC roles" test "$(grep -c -e 'name: stackyard-env-sa$' -e 'name: stackyard-env-rbac$' -e 'name: stackyard-env-rbac-writer$' <<<"$out")" = 3
check "default: manager ChartPolicy role and binding" test "$(grep -c 'name: stackyard-manager-chartpolicy$' <<<"$out")" = 3
check "default: manager bind is narrow in its base role" has 'stackyard-env-apply' <<<"$out"
check "default: apply-scope VAP" has 'name: stackyard-apply-scope' <<<"$out"
check "default: image tag v<appVersion>" has 'image: "ghcr.io/hotpathsystems/stackyard:v0.1.0"' <<<"$out"
check "default: all three manager VAPs match the manager SA" test "$(grep -c "endsWith(':stackyard-manager')" <<<"$out")" = 3
check "default: no token mount" lacks github-token-file <<<"$out"

out=$(tpl --set image.tag=foo --set image.digest="$DIGEST")
check "digest overrides tag" has "image: \"ghcr.io/hotpathsystems/stackyard@$DIGEST\"" <<<"$out"
check "digest overrides tag (no :foo)" lacks ':foo' <<<"$out"

out=$(tpl --set image.tag=foo)
check "tag used without digest" has 'stackyard:foo"' <<<"$out"

out=$(tpl --set crds.install=false)
check "crds.install=false drops CRDs" lacks CustomResourceDefinition <<<"$out"

out=$(tpl --set policies.install=false)
check "policies.install=false drops VAPs" lacks ValidatingAdmissionPolicy <<<"$out"
# Without the admission policies the manager must not keep the unrestricted bind or ClusterRoleBinding
# writes ChartPolicy needs: ChartPolicy is then inert (fail-safe), not unconfined.
check "policies.install=false drops the manager's ChartPolicy role" lacks 'stackyard-manager-chartpolicy' <<<"$out"
check "policies.install=false leaves no unrestricted bind" lacks "verbs: \[bind, delete\]" <<<"$out"
check "default: the unrestricted bind is only in the ChartPolicy role" has "verbs: \[bind, delete\]" <<<"$default"
check "policies.install=false drops the preview params" lacks 'name: stackyard-preview$' <<<"$out"

# The preview Ingress policy is always on (an empty domain refuses every Ingress).
check "default: preview Ingress policy" has 'name: stackyard-preview-ingress' <<<"$default"
check "default: preview off (empty domain)" has 'domain: ""' <<<"$default"
out=$(tpl -n other-ns --set preview.domain=preview.example.com --set preview.ingressClass=nginx --set 'preview.ingressAnnotations={cert-manager.io/cluster-issuer,a.example/b}' \
  --set preview.controllerNamespace=ingress-nginx --set preview.controllerPodLabels.app=ingress-nginx --set preview.controllerPodLabels.tier=edge)
check "preview domain reaches the params" has 'domain: "preview.example.com"' <<<"$out"
check "preview class reaches the params" has 'ingressClass: "nginx"' <<<"$out"
check "preview annotations joined" has 'ingressAnnotations: "cert-manager.io/cluster-issuer,a.example/b"' <<<"$out"
check "preview params in the release namespace" has 'namespace: other-ns' <<<"$(grep -A3 'name: stackyard-preview$' <<<"$out")"
refused "nginx snippet annotation refused at render" "lets a team's Ingress escape its host" --set 'preview.ingressAnnotations={nginx.ingress.kubernetes.io/configuration-snippet}'
refused "preview domain without a class is refused" "ingressClass" --set preview.domain=preview.example.com
check "preview flags reach the manager" has '"--preview-domain=preview.example.com"' <<<"$out"
check "preview pod labels flattened" has '"--preview-controller-pod-labels=app=ingress-nginx,tier=edge"' <<<"$out"
check "preview class reaches the manager" has '"--preview-ingress-class=nginx"' <<<"$out"
check "preview annotations reach the manager" has '"--preview-ingress-annotations=cert-manager.io/cluster-issuer,a.example/b"' <<<"$out"
check "preview controller namespace reaches the manager" has '"--preview-controller-namespace=ingress-nginx"' <<<"$out"
check "default: no preview flags" lacks 'preview-domain' <<<"$default"
check "default: subdomains off in the params" lacks 'subdomains: "true"' <<<"$default"
check "preview on: subdomains still off (params)" lacks 'subdomains: "true"' <<<"$out"
check "preview on: subdomains still off (manager)" lacks '"--preview-subdomains"' <<<"$out"
sub=$(tpl --set preview.domain=preview.example.com --set preview.ingressClass=nginx --set preview.controllerNamespace=ingress-nginx \
  --set preview.controllerPodLabels.app=ingress-nginx --set preview.subdomains=true)
check "subdomains reach the params" has 'subdomains: "true"' <<<"$(grep -A13 'name: stackyard-preview$' <<<"$sub")"
check "subdomains reach the manager" has '"--preview-subdomains"' <<<"$sub"
check "preview on: prefixes still off (params)" lacks 'prefixes: "true"' <<<"$out"
check "preview on: prefixes still off (manager)" lacks '"--preview-prefixes"' <<<"$out"
pfx=$(tpl --set preview.domain=preview.example.com --set preview.ingressClass=nginx --set preview.controllerNamespace=ingress-nginx \
  --set preview.controllerPodLabels.app=ingress-nginx --set preview.prefixes=true)
check "prefixes reach the params" has 'prefixes: "true"' <<<"$(grep -A13 'name: stackyard-preview$' <<<"$pfx")"
check "prefixes reach the manager" has '"--preview-prefixes"' <<<"$pfx"
pin=(--set preview.domain=preview.example.com --set preview.ingressClass=nginx --set preview.controllerNamespace=ingress-nginx --set preview.controllerPodLabels.app=ingress-nginx)
mw=traefik.ingress.kubernetes.io/router.middlewares
out=$(tpl "${pin[@]}" --set-json "preview.ingressAnnotationValues={\"$mw\":[\"ns-cors@kubernetescrd,ns-a@kubernetescrd\",\"ns-cors@kubernetescrd,ns-b@kubernetescrd\"]}")
check "pinned values reach the params (key=value lines, commas kept)" has "ingressAnnotationValues: \"$mw=ns-cors@kubernetescrd,ns-a@kubernetescrd\\\\n$mw=ns-cors@kubernetescrd,ns-b@kubernetescrd\"" <<<"$out"
check "pinned values reach the manager" has "\"--preview-ingress-annotation-values=$mw=ns-cors@kubernetescrd,ns-a@kubernetescrd\\\\n$mw=ns-cors@kubernetescrd,ns-b@kubernetescrd\"" <<<"$out"
out=$(tpl "${pin[@]}" --set-json "preview.ingressAnnotationValues={\"$mw\":[\"ns-a@kubernetescrd,ns-b@kubernetescrd\"]}")
check "a pinned dangerous key still renders (the render guard reads only bare annotations)" has "\"--preview-ingress-annotation-values=$mw=ns-a@kubernetescrd,ns-b@kubernetescrd\"" <<<"$out"
check "default: no pinned values in the params" lacks 'ingressAnnotationValues: ' <<<"$default"
check "preview on without pins: no pinned flag" lacks 'annotation-values' <<<"$(tpl "${pin[@]}")"
refused "pinned value with surrounding whitespace rejected" "ingressAnnotationValues" "${pin[@]}" --set-json "preview.ingressAnnotationValues={\"$mw\":[\"a \"]}"
refused "pinned value with a newline rejected" "ingressAnnotationValues" "${pin[@]}" --set-json "preview.ingressAnnotationValues={\"$mw\":[\"a\\nb\"]}"
refused "pinned values without a domain rejected" "ingressAnnotationValues" --set-json "preview.ingressAnnotationValues={\"$mw\":[\"a\"]}"
check "preview on without pins: no pinned key in the ConfigMap" lacks 'ingressAnnotationValues:' <<<"$(grep -A13 'name: stackyard-preview$' <<<"$(tpl "${pin[@]}")")"
refused "pin key that is not a qualified name rejected" "invalid propertyName" "${pin[@]}" --set-json 'preview.ingressAnnotationValues={"not a key":["a"]}'
refused "pin key with = rejected" "invalid propertyName" "${pin[@]}" --set-json 'preview.ingressAnnotationValues={"a.example/b=c":["a"]}'
refused "pin key with an empty name rejected" "invalid propertyName" "${pin[@]}" --set-json 'preview.ingressAnnotationValues={"a.example/":["a"]}'
refused "pin with an empty list rejected" "/preview/ingressAnnotationValues" "${pin[@]}" --set-json 'preview.ingressAnnotationValues={"a.example/b":[]}'
refused "pin value padded with NBSP rejected" "/preview/ingressAnnotationValues" "${pin[@]}" --set-json 'preview.ingressAnnotationValues={"a.example/b":["a\u00a0"]}'
refused "pin value led by U+2003 rejected" "/preview/ingressAnnotationValues" "${pin[@]}" --set-json 'preview.ingressAnnotationValues={"a.example/b":["\u2003a"]}'
refused "pin value ending in a vertical tab rejected" "/preview/ingressAnnotationValues" "${pin[@]}" --set-json 'preview.ingressAnnotationValues={"a.example/b":["a\u000b"]}'
refused "pin value ending in NEL rejected" "/preview/ingressAnnotationValues" "${pin[@]}" --set-json 'preview.ingressAnnotationValues={"a.example/b":["a\u0085"]}'
check "pin value with inner NBSP and a valid key renders" tpl "${pin[@]}" --set-json 'preview.ingressAnnotationValues={"a.example/b":["a\u00a0b"]}'
refused "a key both bare and pinned is rejected" "a.example/b" "${pin[@]}" --set 'preview.ingressAnnotations={a.example/b}' --set-json 'preview.ingressAnnotationValues={"a.example/b":["a"]}'
refused "prefixes without a domain rejected" "at '/preview/prefixes'" --set preview.prefixes=true
refused "subdomains without a domain rejected" "at '/preview/subdomains'" --set preview.subdomains=true
refused "non-boolean prefixes rejected" "at '/preview/prefixes'" --set-string preview.prefixes=yes
refused "non-boolean subdomains rejected" "at '/preview/subdomains'" --set-string preview.subdomains=yes
refused "preview domain without the controller is refused" "controllerNamespace" --set preview.domain=preview.example.com --set preview.ingressClass=nginx
refused "malformed preview domain rejected" "at '/preview/domain'" --set preview.domain=.Bad.example

out=$(helm template stackyard "$CHART" -n other-ns --kube-version "$KV" --set serviceAccount.name=mgr)
check "SA name reaches the VAPs" has "endsWith(':mgr')" <<<"$out"
check "namespace reaches the lease Role" has 'namespace: other-ns' <<<"$out"
check "namespace and SA name reach the binding" has 'name: mgr' <<<"$out"

out=$(tpl --set github.tokenSecret=gh-token --set registry.authSecret=reg-auth)
check "tokenSecret mounts the token" has 'secretName: gh-token' <<<"$out"
check "tokenSecret sets the flag" has '--github-token-file=/var/run/stackyard/github/token' <<<"$out"
check "authSecret sets the flag" has '--registry-auth-file=/var/run/stackyard/registry/config.json' <<<"$out"

out=$(tpl --set github.app.id=2345678 --set github.app.installationId=98765432 --set github.app.keySecret=gh-app)
check "app mounts the key Secret" has 'secretName: gh-app' <<<"$out"
check "app sets the id flags" has '"--github-app-id=2345678"' <<<"$out"
check "app sets the installation flag" has '"--github-app-installation-id=98765432"' <<<"$out"
check "app sets the key flag" has '--github-app-key-file=/var/run/stackyard/github/private-key' <<<"$out"
check "app sets no token flag" lacks 'github-token-file' <<<"$out"
refused "app with tokenSecret is refused" "not both" --set github.tokenSecret=t --set github.app.id=1 --set github.app.installationId=2 --set github.app.keySecret=k
refused "app key without ids is refused" "needs github.app.id" --set github.app.keySecret=k
check "default: no chart URL prefixes" lacks 'chart-url-prefix' <<<"$default"
out=$(tpl --set 'chartUrlPrefixes={https://charts.example.com/a/,https://charts.example.com/b/}')
check "chartUrlPrefixes joined" has '"--chart-url-prefix=https://charts.example.com/a/,https://charts.example.com/b/"' <<<"$out"
refused "non-https chart URL prefix refused" "chartUrlPrefixes" --set 'chartUrlPrefixes={http://charts.example.com/}'

out=$(tpl --set 'registry.allowedRegistries={ghcr.io,example.com}' --set maxEnvironments=7 --set-string envQuota.ingresses=12 --set replicas=1 --set leaderElection.enabled=false --set goMemLimit=)
check "allowedRegistries joined" has '--allowed-registries=ghcr.io,example.com' <<<"$out"
check "maxEnvironments flag" has '--max-environments=7' <<<"$out"
check "envQuota.ingresses flag" has '--env-quota-ingresses=12' <<<"$out"
check "leaderElection=false drops the flag" lacks '--leader-elect' <<<"$out"
check "empty goMemLimit drops GOMEMLIMIT" lacks GOMEMLIMIT <<<"$out"

refused "replicas=2 without leader election is refused" 'replicas > 1 requires leaderElection.enabled' --set replicas=2 --set leaderElection.enabled=false
check "replicas=2 with leader election renders" tpl --set replicas=2
check "default: 2 replicas" has '^  replicas: 2$' <<<"$default"
check "default: PDB minAvailable 1" has 'minAvailable: 1' <<<"$default"
check "default: soft spread over nodes and zones" test "$(grep -c 'whenUnsatisfiable: ScheduleAnyway' <<<"$default")" = 2
check "replicas=1: no PDB (it would block drains)" lacks 'kind: PodDisruptionBudget' <<<"$(tpl --set replicas=1)"
check "topologySpread=false: no constraints" lacks 'topologySpreadConstraints' <<<"$(tpl --set topologySpread=false)"
refused "malformed digest rejected by schema" "at '/image/digest'" --set image.digest=sha256:xyz
refused "unknown value rejected by schema" "additional properties 'nonsense' not allowed" --set nonsense=1

refused "extraArgs cannot enable insecure github" 'use github.allowInsecure, not extraArgs' --set 'extraArgs={--allow-insecure-github}'
for bad in https://ghcr.io ghcr.io/path 10.0.0.1 '[::1]' 'a b'; do
  refused "registry '$bad' rejected by schema" "at '/registry/allowedRegistries/0'" --set "registry.allowedRegistries={$bad}"
done
check "registry host:port accepted" tpl --set 'registry.allowedRegistries={registry.local:5000}'

check "default: no extra objects" lacks 'templates/extra-objects.yaml' <<<"$default"
out=$(tpl --set-json 'extraObjects=[{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"{{ .Release.Namespace }}-map"}}]')
# toYaml quotes a value starting with "{{", so tpl leaves it single-quoted.
check "extraObjects: map entry rendered with tpl" has "name: 'stackyard-system-map'$" <<<"$out"
out=$(tpl --set-json 'extraObjects=["apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Namespace }}-str\n"]')
check "extraObjects: string entry rendered with tpl" has 'name: stackyard-system-str$' <<<"$out"
out=$(tpl --set-json 'extraObjects=[{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"a"}},"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: b\n"]')
check "extraObjects: two entries, two documents" test "$(grep -c '^# Source: stackyard/templates/extra-objects.yaml$' <<<"$out")" = 2
refused "extraObjects: number entry rejected by schema" "at '/extraObjects/0'" --set-json 'extraObjects=[1]'
refused "extraObjects: bool entry rejected by schema" "at '/extraObjects/0'" --set-json 'extraObjects=[true]'

n=$(notes)
check "default notes: rendered" has 'Next steps:' <<<"$n"
check "default notes: no warnings" lacks WARNING <<<"$n"
out=$default
check "default: leases are a namespaced Role" has 'kind: Role$' <<<"$out"
check "default: lease Role in release namespace" has 'name: stackyard-manager-leader-election' <<<"$out"
check "default: no cluster-wide lease rule" test "$(awk '/^kind: ClusterRole$/{c=1} /^kind: /&&!/ClusterRole$/{c=0} c&&/leases/' <<<"$out" | wc -l)" = 0
check "default: runAsGroup set" has 'runAsGroup: 65532' <<<"$out"
check "default: metrics reader ClusterRole" has 'name: stackyard-metrics-reader' <<<"$out"
out=$(tpl --set metrics.readerClusterRole=false)
check "metrics.readerClusterRole=false drops it" lacks stackyard-metrics-reader <<<"$out"
n=$(notes --set github.allowInsecure=true)
check "allowInsecure warns" has 'WARNING: github.allowInsecure' <<<"$n"
n=$(notes --set 'registry.allowedRegistries={example.com}')
check "custom registries warn" has 'WARNING: registry.allowedRegistries' <<<"$n"
check "args are quoted" has '"--max-environments=400"' <<<"$out"

exit $fail
