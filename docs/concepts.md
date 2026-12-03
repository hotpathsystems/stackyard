# Concepts

**For everyone who uses or operates stackyard.** This page explains the model: the five kinds and who owns each, how refs become commits, what an environment namespace contains, how an Environment moves through its lifecycle, and the trust model. Field-level detail is in [reference](reference.md).

## The five kinds

| Kind | Scope | Owned by | What it is |
|---|---|---|---|
| `DependencyClass` | cluster | platform admin | A way to satisfy a dependency: a `postgres` class (a database on a shared CloudNativePG cluster, or on any PostgreSQL in direct mode) or an `external` class (a Secret and the egress to allow). See [dependencies](dependencies.md). |
| `ChartPolicy` | cluster | platform admin | Lets the charts of selected Systems render RBAC objects and namespaced custom resources, up to a ceiling the admin writes. Without one, charts may render neither. See [chart-policy](chart-policy.md). |
| `System` | namespace | the app team | One product: its components (repo, chart path, image, default ref) and dependencies (allowed classes). See [writing-charts](writing-charts.md). |
| `Environment` | namespace | the app team, developers, or CI | One instance of a System: a pin per component, a class per dependency, and an optional `ttl`. |
| `EnvironmentRevision` | namespace | the controller | The immutable result of resolving an Environment: commits and image digests, never tags or branches. You read these; you do not write them. |

The platform admin sets up the cluster-wide kinds once. The app team defines Systems and charts. Anyone who can create an Environment in a System's namespace can run that System, which is why the namespace is the access boundary for previews.

```text
  platform admin                     app team                    controller
  ──────────────                     ────────                    ──────────
  DependencyClass ─┐
  ChartPolicy ─────┤        System ──┐
                   │                 ├──> Environment ──> EnvironmentRevision
                   └── allowed by ───┘        │             (commits + digests)
                                              v
                              namespace sy-<8 hex>-<name>
                              charts applied, dependencies provisioned
```

## From refs to commits and digests

An Environment can say what to run in three ways per component: `commit` (an exact 40-character SHA), `ref` (a branch or tag name), or `pullRequest` (a pull request number in the System's repository). If a component has no pin, it uses the System's `defaultRef`.

The controller resolves each pin before it deploys anything:

- A `commit` is used as is.
- A `ref` or `pullRequest` is looked up on GitHub and becomes the commit it points to at that moment.
- The image tag `sha-<commit>` is looked up in the registry and becomes a digest, `image@sha256:...`. A digest is what gets deployed, so a tag that is later moved cannot change what runs.

The result is written to an `EnvironmentRevision` that contains only commits and digests. The revision is immutable. Each Environment keeps its last five revisions, and always keeps the one it is running and the one it is moving to.

Why pins matter:

- **A commit pin is reproducible.** The same Environment deploys the same bytes on every reconcile, and the revision records exactly what was deployed.
- **A ref pin moves.** It is looked up again on each reconcile, so it follows the branch. That is what you want for a long-lived environment, and not what you want when you are reproducing a bug.
- **A pull request pin moves with the pull request.** It follows the head commit, so each push deploys the new code.

stackyard does not receive webhooks. A Ready Environment is reconciled again about every 5 minutes, so a push to a followed branch or pull request lands within roughly that time, once its image exists. Editing the Environment triggers a reconcile immediately.

## The environment namespace

Each Environment gets one workload namespace, named `sy-<8 hex>-<environment name>`, truncated to 63 characters. The namespace is the unit of isolation. Everything stackyard creates for an Environment carries the label `stackyard.dev/environment-uid`, which is the Environment's UID.

Inside the namespace:

- **Pod Security `restricted`.** The namespace is labelled `pod-security.kubernetes.io/enforce=restricted`. Charts that ask for privileged pods, host networking, host paths and similar are refused before they reach the cluster.
- **NetworkPolicies.** The namespace starts default-deny. It then allows traffic within the namespace, DNS, the ingress controller, and the egress a dependency needs (for example to its database).
- **Quota and defaults.** A `ResourceQuota` named `stackyard-quota` caps the namespace, and a `LimitRange` named `stackyard-defaults` gives containers default requests and limits. The pod, CPU, memory and secret quotas are configurable (see [install](install.md)).
- **The apply identity.** stackyard creates a ServiceAccount called `stackyard-apply` with a RoleBinding in the namespace. The manager does not apply chart output with its own permissions. It impersonates this ServiceAccount, so the Kubernetes API enforces what a chart is allowed to do inside the namespace.

Charts cannot create the objects stackyard uses for its own guardrails, such as the `stackyard-apply` binding. Cluster-scoped objects a chart creates must start with a prefix stackyard supplies, so that environments cannot overwrite each other's cluster objects. See [writing-charts](writing-charts.md).

## Lifecycle

An Environment moves through four conditions, in order. Each one waits for the one before it.

1. **`Resolved`**: pins are turned into a revision.
2. **`DependenciesReady`**: the Environment's dependencies are provisioned, for example its database.
3. **`Deployed`**: the charts are rendered, checked against the rules, and applied.
4. **`Ready`**: the workloads are Available.

A failure at one stage marks the later stages as waiting. The [operations](operations.md#conditions) page lists every reason.

**TTL.** An Environment with a `ttl` expires that long after it was first reconciled. Changing `ttl` or the `stackyard.dev/extend` annotation restarts the clock. When it expires, the Environment is deleted, unless it carries `stackyard.dev/pinned="true"`. Warnings are emitted 24 hours and 1 hour before expiry, each only when the `ttl` is longer than that threshold. The maximum `ttl` is 720 hours.

**Capacity.** The controller admits at most 400 Environments across the cluster by default. A DependencyClass can also set its own `maxEnvironments`. When a limit is reached, new Environments wait with `Resolved=False/CapacityExceeded` and are admitted oldest first. An Environment that is already admitted is never evicted to make room.

**Teardown.** Deleting an Environment removes its namespace, its cluster-scoped RBAC objects and its dependencies. A finalizer keeps the Environment around until that is done. The `Deprovisioned` condition shows progress. If a step cannot finish, the reason says so. With `stackyard.dev/orphan-on-delete="true"`, the namespace, cluster RBAC and dependency objects are left in place and a `Warning Orphaned` event lists them. See [getting-started](getting-started.md#delete-an-environment).

## Trust model

In v0.1 every Environment is `Trusted`. That means the code it runs is code your organisation has reviewed and merged: the repositories in your Systems are the source. Pull requests from forks are refused with `Resolved=False/UntrustedNotSupported`, and `Untrusted` is not accepted by the API yet. Anyone who can write a chart in a System's repository can make the cluster run what the chart says, within the limits the chart policies and the namespace rules allow. Read [security](security.md) before you point stackyard at a shared cluster.
