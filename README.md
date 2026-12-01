# stackyard

stackyard is a Kubernetes controller that provisions isolated environments for multi-repo software systems. A **System** declares the components (Helm charts that live in git repos, plus an image each) and the dependencies they need. An **Environment** picks a git commit per component and a dependency class per dependency, and the controller turns that into a running, namespaced copy of the whole system.

For each Environment the controller resolves refs, pull requests and image tags to exact commits and image digests, provisions dependencies (a logical database on a shared CloudNativePG cluster, or a pointer to an existing external service), renders the charts client-side, validates the output against an allowlist, and applies it into a dedicated, locked-down namespace. Environments expire on a TTL and are torn down completely, dependencies included. It is driven with plain `kubectl`.

## Status

**v0.1, alpha.** The API (`stackyard.dev/v1alpha1`) may change incompatibly between releases and there are no conversion webhooks before v1beta1, so an upgrade may mean deleting and recreating objects (release notes will say). Read [docs/security.md](docs/security.md) before pointing it at a shared cluster.

## Concepts

| Kind | Scope | Owned by | What it is |
|---|---|---|---|
| `DependencyClass` | cluster | platform admin | A way to satisfy a dependency: `postgres` (a database on a shared CloudNativePG cluster) or `external` (a Secret, plus the egress to allow). |
| `System` | namespace (a team's) | the team | The components (repo, chart path, image) and dependencies (allowed classes) of one product. |
| `Environment` | same namespace as its System | the team | One instance of the System: a commit per component, a class per dependency, an optional `ttl`. |
| `EnvironmentRevision` | same namespace as its Environment | the controller | The immutable resolved result: commits and image digests only, never tags or branches. |

```yaml
apiVersion: stackyard.dev/v1alpha1
kind: System
metadata: {name: shop}
spec:
  components:
    - name: checkout-api
      repo: acme/checkout          # GitHub owner/name
      chartPath: deploy/chart
      image: ghcr.io/acme/checkout
      defaultRef: main
---
apiVersion: stackyard.dev/v1alpha1
kind: Environment
metadata: {name: alice-checkout}
spec:
  systemName: shop
  ttl: 72h
  components:
    checkout-api:
      pullRequest: 123             # or commit: <40 hex>, or ref: my-branch
```

`kubectl get environments` shows readiness; `kubectl describe environment alice-checkout` shows the conditions (`Resolved`, `DependenciesReady`, `Deployed`, `Ready`, `Expired`, `Deprovisioned`). The full contract is in [docs/design/v0.1.md](docs/design/v0.1.md).

## Requirements

- Kubernetes **1.32 or newer**. stackyard relies on ValidatingAdmissionPolicy (GA in 1.30), CRD CEL validation including the `isCIDR`/`cidr()` library (on by default since 1.31, GA in 1.33) and CRD `selectableFields` (GA in 1.32). Minimum 1.32 (untested); CI tests 1.34 (kind) and 1.37 (envtest).
- A CNI that enforces `NetworkPolicy` (environment isolation depends on it).
- Helm 3.8 or newer to install the chart (OCI support).
- For `postgres` classes: a [CloudNativePG](https://cloudnative-pg.io) cluster with `enableSuperuserAccess: true` (tested with v1.30).
- Charts must be in GitHub repos reachable from the manager, and their images pinned by digest after resolution (the registry must be in the allowlist).

## Install

```sh
kubectl create ns stackyard-system
kubectl label ns stackyard-system pod-security.kubernetes.io/enforce=restricted
helm install stackyard oci://ghcr.io/jacobbrewer1/charts/stackyard --version 0.1.0 -n stackyard-system
```

Create and label the namespace first so the manager never runs unrestricted. The chart is the only supported install path. It installs the CRDs (kept on uninstall), the manager and its RBAC, and the admission policies that confine the manager. The manager image is pinned by digest in released charts. See `deploy/helm/stackyard/values.yaml` for every setting: GitHub token Secret (`github.tokenSecret`), allowed registries, caps, quotas, timeouts, replicas and leader election.

Verify the signatures first (see [docs/security.md](docs/security.md#verifying-releases)). Two things the chart deliberately does not do:

- **Grant dependency access.** For each `postgres` or `external` class a cluster admin applies a Role next to the dependency; copy and edit the examples in [`config/rbac/examples/`](config/rbac/examples).
- **Create a GitHub token.** Without `github.tokenSecret` GitHub is called unauthenticated (60 requests/hour). Create a Secret with key `token` and set the value.

CRDs are copied from `config/crd` by `make generate`. With `crds.install=false` you manage them yourself.

## Quickstart

Needs Docker, [kind](https://kind.sigs.k8s.io), kubectl and Helm. From a checkout:

```sh
hack/quickstart.sh        # or: make quickstart
```

It creates a kind cluster (`stackyard-quickstart`), builds and loads the manager image and a fake GitHub that serves the charts under `examples/`, installs the chart, applies `examples/shop` (a System of three components) in namespace `shop-demo`, waits for it to be Ready and prints `kubectl get environments -A`. This is the same script `make e2e` uses to set up its cluster, so CI exercises what you run. `kind delete cluster --name stackyard-quickstart` removes it.

## Development

`make help` lists the targets. `make fmt-check vet test helm-test` is the pre-push check, `make verify-generate` checks generated code, CRDs, RBAC and the chart copies are current, `make e2e` runs the kind suite (`make e2e-down` removes the cluster).

## More

- [docs/design/v0.1.md](docs/design/v0.1.md): the design contract.
- [docs/security.md](docs/security.md): threat model, controls and known limitations.
- [examples/](examples): the example Systems used by the quickstart and e2e suite.
- [CHANGELOG.md](CHANGELOG.md)

Apache License 2.0, see [LICENSE](LICENSE).
