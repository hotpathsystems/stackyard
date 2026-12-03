# Getting started

**For developers and evaluators.** This page runs stackyard on a local kind cluster, shows you how to read and change an Environment, and then points at what a real GitHub setup needs. Read [concepts](concepts.md) for the model behind the objects you will see.

## Run the quickstart

You need Docker, [kind](https://kind.sigs.k8s.io), kubectl and Helm. From a checkout of this repository:

```sh
hack/quickstart.sh
```

The script is safe to re-run. It:

1. Creates a kind cluster named `stackyard-quickstart` (set `STACKYARD_CLUSTER` to change the name).
2. Builds the manager image and a fake GitHub image, and loads both into the cluster.
3. Installs the chart from `deploy/helm/stackyard` into `stackyard-system`, with the manager pointed at the fake GitHub.
4. Applies the `shop` example, a System with three components, and an Environment named `alice-shop`, both in the `shop-demo` namespace.
5. Waits for `alice-shop` to become Ready and prints `kubectl get environments -A`.

The fake GitHub serves the repositories under `examples/`. The quickstart allows plain HTTP for it, so those Helm settings are for this demo only. Do not reuse them on a real cluster. Set `STACKYARD_EXAMPLES=0` to install the manager without the example.

To remove the cluster:

```sh
kind delete cluster --name stackyard-quickstart
```

## Watch an Environment come up

List Environments in every namespace:

```sh
kubectl get environments -A
```

The printer columns are:

| Column | Meaning |
|---|---|
| `System` | The System the Environment instantiates. |
| `Ready` | The `Ready` condition's status. |
| `Namespace` | The workload namespace the charts are applied into. |
| `Host` | The preview host, when preview Ingress is on. Empty in the quickstart. |
| `Expires` | When the TTL ends, if the Environment has a `ttl`. |
| `Age` | When the object was created. |

For the detail, describe it:

```sh
kubectl -n shop-demo describe environment alice-shop
```

The conditions are evaluated in order, and each one waits for the one before it:

1. `Resolved`: refs, pull requests and image tags are turned into commits and digests.
2. `DependenciesReady`: dependencies such as databases are provisioned. The shop example has none.
3. `Deployed`: the charts are rendered and applied.
4. `Ready`: the workloads are Available.

If a stage fails, the later stages show `Unknown` or `Blocked`, and `Ready` is `False` with the same reason. To print just the conditions:

```sh
kubectl -n shop-demo get environment alice-shop \
  -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason} {.message}{"\n"}{end}'
```

Every reason and what to do about it is listed in [operations](operations.md#conditions).

## Find the workload namespace and preview host

Each Environment gets its own namespace, named `sy-<8 hex>-<environment name>`. Find it in the status:

```sh
kubectl -n shop-demo get environment alice-shop -o jsonpath='{.status.namespace}{"\n"}'
kubectl -n "$(kubectl -n shop-demo get environment alice-shop -o jsonpath='{.status.namespace}')" get all
```

`status.host` is set only when the charts render an Ingress and preview Ingress is configured. See [preview-ingress](preview-ingress.md).

## Change a pin

Each component's pin is one of `commit`, `ref` or `pullRequest`. Set at most one, or none to use the System's `defaultRef`. Edit the Environment and apply it:

```sh
kubectl -n shop-demo edit environment alice-shop
```

For example, change the `checkout-api` entry to follow a branch:

```yaml
spec:
  components:
    checkout-api:
      ref: main
```

What happens after you save:

- A `commit` pin never moves. It is the exact commit that gets built.
- A `ref` pin is looked up again on each reconcile, so a new push to that branch rolls the Environment forward.
- A `pullRequest` pin follows the pull request's head commit. Fork pull requests are refused with `Resolved=False/UntrustedNotSupported`.
- A change that resolves to different commits or image digests produces a new `EnvironmentRevision`, and the charts are applied again. The workloads roll to the new images. Each Environment keeps its last five revisions.

If the commit or the image cannot be found, the reason tells you which: see the `Resolved` row in [operations](operations.md#conditions).

## Set a TTL, extend it, or pin it

The `ttl` field sets how long the Environment lives, counted from when it was first reconciled. It can be at most `720h`. An Environment without a `ttl` never expires.

```sh
kubectl -n shop-demo patch environment alice-shop --type merge -p '{"spec":{"ttl":"72h"}}'
```

Three annotations control the clock:

| Annotation | Effect |
|---|---|
| `stackyard.dev/extend` | Any string. Changing its value restarts the TTL from now. Use a timestamp: `kubectl -n shop-demo annotate environment alice-shop stackyard.dev/extend="$(date -u +%s)" --overwrite` |
| `stackyard.dev/pinned="true"` | Keeps the Environment after it expires. |
| `stackyard.dev/orphan-on-delete="true"` | Leaves resources behind when the Environment is deleted. See [Delete an Environment](#delete-an-environment). |

stackyard warns with a `Warning ExpiringSoon` event 24 hours and 1 hour before expiry (a warning is skipped when the `ttl` is not longer than its threshold), and an expired Environment is deleted with a `Normal Expired` event. If you clear `spec.ttl`, the `Expired` condition is removed.

## Delete an Environment

Deleting the Environment tears down everything it created: the namespace, its cluster-scoped RBAC objects, and its dependencies, such as a per-environment database and role.

```sh
kubectl -n shop-demo delete environment alice-shop
```

Watch the `Deprovisioned` condition while it runs. If a dependency cannot be removed, the reason is `DependencyStuck` after the dependency timeout (5 minutes by default). The event then suggests orphan-on-delete.

To keep the namespace, cluster RBAC and dependency objects, set the annotation before you delete:

```sh
kubectl -n shop-demo annotate environment alice-shop stackyard.dev/orphan-on-delete=true
kubectl -n shop-demo delete environment alice-shop
```

stackyard then records a `Warning Orphaned` event that lists what was left in place. You remove those by hand.

## Use real GitHub repositories

The quickstart uses fake repositories. To use your own, you need three things: repositories that follow the contract below, a System and Environment that point at them, and a GitHub token for the manager.

### What a component repository needs

- **A Helm chart** at `chartPath` in the repository. It must render only the kinds stackyard allows. See [writing-charts](writing-charts.md).
- **An image pushed by your CI** with the tag `sha-<commit>`, where `<commit>` is the full commit SHA. The manager resolves the image by that tag and pins it by digest. The tag template is configurable, see [install](install.md).

Until the image exists, the Environment waits in `Resolved=False/ImageNotFound`, retrying every 30 seconds. After 15 minutes it reports `ResolutionTimedOut` and keeps polling every 5 minutes.

### A minimal real System and Environment

```yaml
apiVersion: stackyard.dev/v1alpha1
kind: System
metadata:
  name: shop
  namespace: team-a
spec:
  components:
    - name: checkout-api
      repo: acme/checkout
      chartPath: deploy/chart
      image: ghcr.io/acme/checkout
      defaultRef: main
---
apiVersion: stackyard.dev/v1alpha1
kind: Environment
metadata:
  name: alice-checkout
  namespace: team-a
spec:
  systemName: shop
  ttl: 72h
  components:
    checkout-api:
      pullRequest: 123
```

Create the namespace first (a System must be in the same namespace as the Environments that use it), then apply both:

```sh
kubectl create namespace team-a
kubectl apply -f system-and-environment.yaml
```

Use `ghcr.io/acme/checkout` (or your own registry) as `image`, and the registry must be in the allowlist (`registry.allowedRegistries`, see [install](install.md)).

### The GitHub token

Without a token the manager calls GitHub unauthenticated, which allows 60 requests per hour. Create a Secret in the release namespace with a key named `token`, then point the chart at it:

```sh
kubectl -n stackyard-system create secret generic stackyard-github --from-literal=token='<github token>'
helm upgrade stackyard oci://ghcr.io/hotpathsystems/charts/stackyard --version 0.1.0 \
  -n stackyard-system --reuse-values --set github.tokenSecret=stackyard-github
```

Use a token that can read the component repositories and their pull requests. The chart does not create the token for you.

## Next steps

- [Install and configure](install.md) for production settings: registries, quotas, replicas and the GitHub token.
- [Writing charts](writing-charts.md) for what your chart can render.
- [Dependencies](dependencies.md) to give an Environment a database.
- [CI](ci.md) to create and delete previews from pull requests automatically.
