# Operating stackyard

**Audience:** operators who run the stackyard manager and watch environments in production. It covers the status conditions, events, metrics, logs, leader election, and how to recover from the common failures.

Install and configuration are in [install.md](install.md). Dependency setup, including the CloudNativePG and direct-mode prerequisites, is in [dependencies.md](dependencies.md).

## Where to look first

```sh
kubectl get environments --all-namespaces
kubectl describe environment <name> -n <namespace>
kubectl -n <namespace> get environment <name> \
  -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'
```

`describe` shows the Environment's events. The printed columns are System, Ready, Namespace, Host, Expires and Age.

The stage order is Resolved, then DependenciesReady, then Deployed, then Ready. A failure at one stage sets the later stages to `Unknown` or `Blocked` ("waiting on <condition>") and sets `Ready=False` with the same reason. Start with the first condition that is not `True`.

A transient resolve failure on an Environment that is already applied and unchanged sets only `Resolved=False`. The running environment stays `Ready`.

## Conditions

A **retry** entry says how often the manager re-checks. **Terminal** means the manager will not retry until you change the Environment, its System, or the chart pin. Messages are truncated to 4000 characters.

### Resolved

| Status | Reason | Meaning | Retry, and what to do |
|---|---|---|---|
| True | `Resolved` | Every component's commit, image and chart were resolved. | |
| False | `UntrustedNotSupported` | A pull request's head is in a fork. | Terminal. Use a branch or pull request in the base repository. |
| False | `SystemNotFound` | The System named by `systemName` is not in this namespace. | Retry 30s. Create the System in the Environment's namespace. |
| False | `ResolveFailed` | A generic upstream failure. | Read the message. The manager retries. |
| False | `CapacityExceeded` | `--max-environments` or the DependencyClass's `maxEnvironments` is reached. | Retry 1m. Raise the cap or delete unused environments. Not counted in `stackyard_reconcile_errors_total`. |
| False | `UnknownOverride` | An override key is not defined by the System. | Fix the key in `spec.components` or `spec.dependencies`. |
| False | `RegistryNotAllowed` | The image's registry is not in `registry.allowedRegistries`. | Terminal. Change the image, or add the host to the allowlist (see [install.md](install.md#registries)). |
| False | `InvalidRef` | Bad repository, ref or pull request number, more than one pin, or a ref under `pull/`. | Terminal. Fix the pin. Use `pullRequest` for pull request heads. |
| False | `RateLimited` | GitHub rate limit reached. | Retry at the reset time. See [RateLimited](#ratelimited). |
| False | `RefNotFound` | The branch, tag or commit does not exist in the repository. | Retry 5m. |
| False | `ImageNotFound` | The image tag for the commit does not exist yet. | Retry 30s. See [ImageNotFound and ResolutionTimedOut](#imagenotfound-and-resolutiontimedout). |
| False | `ResolutionTimedOut` | `ImageNotFound` has lasted longer than `resolutionTimeout`. | Keeps polling every 5m. See [ImageNotFound and ResolutionTimedOut](#imagenotfound-and-resolutiontimedout). |
| False | `ClassNotAllowed`, `ClassNotFound`, `ClassTypeMismatch` | The Environment's `className` is not in `allowedClasses`, the class does not exist, or the class's type differs from the dependency's type. | Retry 1m. Fix the Environment or the DependencyClass. |
| False | `PolicyConflict` | Two matching ChartPolicies allow the same custom kind, or name different ceilings. | Fix the overlapping ChartPolicies. |
| False | `PolicyRuleInvalid` | A ChartPolicy rule does not compile. | Fix the rule's CEL expression. |
| False | `PolicyCeilingMissing` | The ceiling ClusterRole named by a ChartPolicy does not exist. | Retry 30s. Create the ceiling. |
| False | `PolicyCeilingInvalid` | The ceiling ClusterRole breaks the ceiling rules. | Retry 30s. See [chart-policy.md](chart-policy.md). |

### DependenciesReady

| Status | Reason | Meaning | Retry, and what to do |
|---|---|---|---|
| True | `NoDependencies` | The System declares no dependencies. | |
| True | `Provisioned` | Every dependency is provisioned. In direct mode the message may end with a note that PUBLIC can still connect to other databases on the instance. | |
| False | `DependencyProvisioning` | A dependency is still being created. | Poll 5s. |
| False | `DependencyFailed` | The provider failed. The message says why: a missing admin Secret or key, a missing grant, a template problem, an unsupported PostgreSQL version, or a cluster without `enableSuperuserAccess`. | Fix the cause named in the message. Retried. |
| False | `OperatorMissing` | The CloudNativePG CRDs are not installed, the Cluster is missing, or the Cluster is not Ready. | Install the operator, create the Cluster, or wait for it to become Ready. See [OperatorMissing](#operatormissing). |
| False | `CapacityExceeded` | The PostgreSQL connection budget is full. | Retry until room frees up. See [CapacityExceeded](#capacityexceeded). |

### Deployed

| Status | Reason | Meaning | Retry, and what to do |
|---|---|---|---|
| True | `Applied` | The chart's objects are applied. | |
| False | `NamespaceFailed` | The workload namespace could not be created or updated. | Read the message. Retried. |
| False | `NamespaceConflict` | A `sy-*` namespace exists that does not carry this environment's UID label. | Terminal. See [NamespaceConflict](#namespaceconflict). |
| False | `BindingFailed` | The binding Secret could not be written. | Read the message. Retried. |
| False | `RBACPropagating` | RBAC for the apply ServiceAccount was just written and is not yet effective. | Retry 2s. Clears on its own. |
| False | `ApplyFailed` | A generic apply failure. | Read the message. Retried. |
| False | `ApplyForbidden` | The API server refused an object: an RBAC object or custom object over the ceiling, or a namespace policy. | Retry 30s. See [ApplyForbidden](#applyforbidden). |
| False | `ClusterObjectConflict` | A cluster-scoped object the chart renders conflicts with one that already exists. The message names it. | Retry 1m. Check the object named in the message. |
| False | `GrantsFailed` | The environment's RBAC grant bindings could not be written. | Read the message. Retried. |
| False | `RenderRejected` | The chart output breaks a render rule. | Terminal if the commit is pinned; otherwise polled every 5m. A missing CRD polls every 30s. See [RenderRejected](#renderrejected). |
| False | `RenderTimeout` | Rendering took longer than 10 seconds. | Simplify the chart. |
| False | `ChartNotFound` | Nothing is under `chartPath` at the resolved commit. | Fix `chartPath` or the pin. Terminal if the commit is pinned; otherwise polled every 5m. |
| False | `ChartRejected` | The chart tarball breaks the limits: 20 MiB decompressed, 2000 files, 5 MiB per file, or it contains links, devices or nested archives. | Shrink the chart or remove the offending entries. Terminal if the commit is pinned; otherwise polled every 5m. |
| False | `FetchUnauthorized` | GitHub returned 401 or 403 for the chart. | Give the manager's token read access to the repository. Terminal if the commit is pinned; otherwise polled every 5m. |
| False | `FetchFailed` | A generic fetch failure. | Read the message. Retried. |
| False | `RateLimited` | GitHub rate limit reached while fetching. | Retry at the reset time. See [RateLimited](#ratelimited). |
| False | `ResolveFailed` | Mapping a custom kind to its API resource failed. | Read the message. Check the kind's CRD and the matching `customKinds` entry in the ChartPolicy. |

### Ready

| Status | Reason | Meaning | Retry, and what to do |
|---|---|---|---|
| True | `Ready` | Every workload in the environment is available. | |
| False | `WorkloadsNotAvailable` | A workload is not yet ready. The message names it and says why: missing, spec not yet observed, `ProgressDeadlineExceeded`, not Available, not ready, kind not served, or a ready check failed. | Poll 10s. A `ProgressDeadlineExceeded` workload is usually a crash loop or an unschedulable pod. Check its pods. |
| Unknown | `ReadFailed` | The manager could not read the workloads. | Retried. |
| False | mirrors the failing stage | The stage before Ready failed. | Fix that stage. |

### Expired

| Status | Reason | Meaning | Action |
|---|---|---|---|
| True | `Expired` | The `ttl` has elapsed and the Environment is being deleted. | |
| True | `Pinned` | The `ttl` has elapsed, but the Environment is kept because it has `stackyard.dev/pinned: "true"`. | Remove the annotation to let it expire. |
| False | `NotExpired` | The `ttl` has not elapsed. | The condition is removed when `spec.ttl` is cleared. |

### Deprovisioned

This condition appears only on Environments that are being deleted.

| Status | Reason | Meaning | Action |
|---|---|---|---|
| False | `Deprovisioning` | Teardown is in progress. | Wait. |
| False | `DependencyStuck` | A dependency has not been removed for longer than `dependencyTimeout`. The message suggests orphaning. | See [Stuck teardown](#stuck-teardown). |
| False | `DeprovisionBlocked` | The dependency's recorded class type has no provider in this manager version. | Check the class's `spec.type` and the manager version. |
| False | `DeprovisionFailed` | A generic failure while removing a dependency. | Read the message. Retried. |
| False | `TeardownFailed` | The workload namespace or another object could not be removed. | Read the message. Retried. |

## Events

Events are attached to the Environment. Read them with `kubectl describe environment <name> -n <namespace>`. Messages are cut at 1000 characters.

| Type | Reason | When | Action |
|---|---|---|---|
| Normal | `PreviewHostChanged` | Preview settings changed or were disabled, so Ingresses were deleted and are being re-rendered. | None needed. |
| Normal | `Pinned` | An expired Environment was kept by `stackyard.dev/pinned`. | Remove the annotation when you no longer need it. |
| Warning | `ExpiringSoon` | 24 hours and 1 hour before expiry, for each threshold smaller than the `ttl`. | To keep the environment, change the `stackyard.dev/extend` annotation. |
| Normal | `Expired` | The `ttl` elapsed and the Environment is being deleted. | None needed. |
| Warning | `PolicyRevoked` | RBAC or custom objects were deleted because no ChartPolicy allows their kind any more. | Re-allow the kind in a ChartPolicy if the environment needs it. |
| Warning | `Orphaned` | Teardown was run with `stackyard.dev/orphan-on-delete`. The event lists what was left in place. | Remove the listed objects by hand when you no longer need them. |
| Warning | `TeardownFailed` | Teardown of an object failed. | Read the message. Retried. |
| Warning | `ForeignNamespace` | The workload namespace is not owned by this Environment, so it was left in place. | Inspect the namespace. Stackyard will not delete it. |
| Warning | `DeprovisionFailed` | A dependency could not be removed. | Read the message. Retried. |
| Warning | `DependencyStuck` | A dependency has not been removed for longer than `dependencyTimeout`. | See [Stuck teardown](#stuck-teardown). |
| Warning | `DeprovisionBlocked` | The dependency's recorded class type has no provider in this manager version. | Check the class's `spec.type` and the manager version. |

## Metrics

The manager serves Prometheus metrics over HTTPS on `metrics.port` (default 8443). Scraping needs `get` on `/metrics`. See [install.md](install.md#metrics-and-health) for binding the reader role. Metrics also include the standard controller-runtime metrics.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `stackyard_environments` | gauge | `phase` | Environments by phase: `Ready`, `NotReady`, `Expired`, `Pinned`, `Terminating`, `CapacityExceeded`. All six are always emitted. |
| `stackyard_reconcile_errors_total` | counter | `reason` | Reconcile errors by reason. The set of reasons is open. `CapacityExceeded` is not counted. |
| `stackyard_phase_duration_seconds` | histogram | `phase` | Time spent in each phase: `resolve`, `dependencies`, `render`, `apply`, `readiness`, `teardown`. |
| `stackyard_finalizer_age_seconds` | gauge | `namespace` | Age of the oldest deletion waiting on the teardown finalizer in each namespace. A series exists only while one is waiting. A failed list fails the scrape. |
| `stackyard_github_ratelimit_remaining` | gauge | | GitHub API calls left in the current window. |
| `stackyard_github_ratelimit_observed_timestamp_seconds` | gauge | | When the rate-limit reading was taken. If it is old, `stackyard_github_ratelimit_remaining` is stale. |
| `stackyard_registry_lookup_seconds` | histogram | | Time per registry lookup. Cache hits are excluded. |

### Suggested alerts

These are starting points in PromQL. Tune the thresholds to your cluster.

```promql
# The manager's metrics are missing (the scrape or the manager is down)
absent(stackyard_environments)

# A deletion has been waiting on teardown for more than 30 minutes
max(stackyard_finalizer_age_seconds) > 1800

# GitHub rate limit is nearly used up
min(stackyard_github_ratelimit_remaining) < 500

# The rate-limit reading is stale; it can fire on a quiet cluster, so widen the window if needed
time() - max(stackyard_github_ratelimit_observed_timestamp_seconds) > 900

# Reconcile errors, by reason
sum by (reason) (rate(stackyard_reconcile_errors_total[10m])) > 0

# Environments refused because the cap is reached
max(stackyard_environments{phase="CapacityExceeded"}) > 0
```

For latency, use the histograms, for example `histogram_quantile(0.95, sum by (le, phase) (rate(stackyard_phase_duration_seconds_bucket[10m])))`.

## Troubleshooting

Start with the condition messages (see [Where to look first](#where-to-look-first)). The recipes below cover the common failures.

### ImageNotFound and ResolutionTimedOut

The manager could not find the image for the component's commit.

1. Read the message. It names the image and the tag.
2. The tag is `imageTagTemplate` applied to the commit. The default is `sha-<commit>`. Check with your registry tooling that `<repository>:<tag>` exists. The build for that commit may still be running.
3. Check that the registry host is in `registry.allowedRegistries`. A host that is not listed is `RegistryNotAllowed`, which is terminal.
4. To skip the lookup, pin `imageDigest` on the component. The digest is then used as given.

`ResolutionTimedOut` means `ImageNotFound` has lasted longer than `resolutionTimeout`. The manager keeps polling every 5 minutes, so once the image exists the Environment resolves without a change.

### RateLimited

GitHub limits the manager's calls.

1. Check `stackyard_github_ratelimit_remaining`. If `stackyard_github_ratelimit_observed_timestamp_seconds` is old, the reading is stale.
2. Without a token, the limit is 60 requests per hour. Configure a GitHub App (`github.app`) or `github.tokenSecret` (see [install.md](install.md#github)).
3. With a token, the manager waits until the reset time and then continues. Pinning `commit` on a component avoids the ref lookup for that component.

### RenderRejected

The chart's output breaks a render rule. The message names the object and the rule. The rules are in [writing-charts.md](writing-charts.md).

- If the commit is pinned, the condition is terminal. Fix the chart, push a new commit, and pin that commit.
- If the commit is not pinned, the manager polls every 5 minutes and picks up a fixed chart on the next resolve.
- If the message says a CRD is missing, install the CRD. The manager polls every 30 seconds.
- RBAC kinds and custom kinds are refused unless a ChartPolicy allows them. See [chart-policy.md](chart-policy.md).

To reproduce the render locally, run `helm template` on the chart with the `stackyard.*` values the chart uses.

### ApplyForbidden

The API server refused an object that the environment's apply ServiceAccount may not write. This usually means an RBAC object or a custom object that is outside the ChartPolicy ceiling.

Check what the apply ServiceAccount may do in the environment's namespace. Replace the names with the ones from your Environment:

```sh
kubectl auth can-i --as=system:serviceaccount:<environment-namespace>:stackyard-apply \
  create <resource> -n <environment-namespace>
```

Then check the ChartPolicy that matches the System, and the ceiling ClusterRole it names. The retry is every 30 seconds.

### CapacityExceeded

There are two different conditions with this reason.

- **`Resolved` is `CapacityExceeded`:** the cluster-wide `maxEnvironments` or the DependencyClass's `maxEnvironments` is reached. Count the Environments with `kubectl get environments --all-namespaces`, or read `stackyard_environments{phase="CapacityExceeded"}`. Raise the cap with `helm upgrade` or delete unused environments. Environments wait and are admitted oldest first.
- **`DependenciesReady` is `CapacityExceeded`:** the PostgreSQL connection budget is full. The message gives the numbers. See [dependencies.md](dependencies.md#connection-budget) for the formula and the fix.

### OperatorMissing

The CloudNativePG resources are not ready for the class.

```sh
kubectl get crd clusters.postgresql.cnpg.io databases.postgresql.cnpg.io databaseroles.postgresql.cnpg.io
kubectl -n <cluster-namespace> get cluster <cluster-name>
```

If a CRD is missing, install the CloudNativePG operator. If the Cluster is missing, create it. If it exists but is not Ready, check its status conditions. The Environment waits until the Cluster is Ready.

A Cluster without `spec.enableSuperuserAccess: true` is reported as `DependencyFailed`, not `OperatorMissing`. Enable the setting.

### DependencyStuck

Teardown could not remove a dependency within `dependencyTimeout`. The message names the dependency and the class.

1. Find out why the provider cannot be reached or changed. Common causes: the cluster or instance is down, the admin Secret was removed or its password rotated and no longer works, or the manager lost its Role.
2. Fix the cause. The manager retries and the Environment finishes deleting.
3. If the dependency is gone for good, or you want to keep its objects, orphan it. See [Stuck teardown](#stuck-teardown).

### NamespaceConflict

A namespace named `sy-*` exists that does not carry this Environment's `stackyard.dev/environment-uid` label. The manager will not adopt a namespace it did not create. The condition is terminal.

Find the namespace named in the message:

```sh
kubectl get namespace <name> -L stackyard.dev/environment-uid
```

If the namespace is unused and you are sure it is not someone else's, delete it. Then change the Environment (for example, add a no-op annotation) to trigger a new attempt. Do not delete a namespace you do not recognise.

### Stuck teardown

Deleting an Environment adds the `stackyard.dev/teardown` finalizer, which holds the object until teardown finishes. Work through these steps in order.

1. **Is the manager running and leading?** Teardown only happens in the leader. Check the pods and the lease (see [HA and leader election](#ha-and-leader-election)).
2. **Read the `Deprovisioned` condition.** `DependencyStuck` names the dependency. `TeardownFailed` and `DeprovisionFailed` name the object or the error.
3. **Fix the cause** and wait. Most stuck deletions clear by themselves once the cause is fixed.
4. **Orphan the dependency** if the provider is gone and you do not need its objects. Annotate the Environment, and the manager leaves the namespace, cluster RBAC and dependency objects in place:

   ```sh
   kubectl -n <namespace> annotate environment <name> stackyard.dev/orphan-on-delete=true
   ```

   The manager must be running for the annotation to be read. The `Orphaned` event lists what remains. Remove those objects yourself.
5. **Last resort: remove the finalizer.** Only do this when the manager is gone for good and you accept that the namespace, the dependency objects and the cluster RBAC are left behind. Check first that `stackyard.dev/teardown` is the only finalizer:

   ```sh
   kubectl -n <namespace> get environment <name> -o jsonpath='{.metadata.finalizers}'
   kubectl -n <namespace> patch environment <name> --type=json \
     -p='[{"op":"remove","path":"/metadata/finalizers"}]'
   ```

   Then clean up the leftovers by hand.

Environments and their namespaces are torn down only while the manager runs. Never remove the finalizer while the manager is still running and able to do the teardown.

## Logs

The manager writes one JSON object per line to stderr, through Go's `slog` JSON handler. Fields include `time`, `level` (`INFO`, `WARN`, `ERROR`) and `msg`, plus key-value pairs such as the environment and dependency names.

```sh
kubectl -n stackyard-system logs deployment/stackyard-manager
kubectl -n stackyard-system logs deployment/stackyard-manager --previous
kubectl -n stackyard-system logs deployment/stackyard-manager | jq -c 'select(.level == "ERROR")'
```

`--previous` shows the last container that crashed. The `jq` filter needs `jq` installed.

## HA and leader election

- The manager runs as active/standby. Only the leader reconciles Environments and tears them down. A standby waits, and takes over if the leader stops.
- The leader is recorded in a Lease named `stackyard.stackyard.dev` in the release namespace:

  ```sh
  kubectl -n stackyard-system get lease stackyard.stackyard.dev -o jsonpath='{.spec.holderIdentity}'
  ```

- A dead leader is replaced within about 15 seconds, the default lease duration.
- On a normal shutdown, the leader releases the Lease, so a rollout hands over without waiting for expiry.
- Only the leader reconciles, so extra replicas add no capacity. Two replicas give one standby.
- With more than one replica, a PodDisruptionBudget keeps one replica running during node drains. Replicas are spread across nodes and zones where the scheduler can manage it.
- `leaderElection.enabled` must be `true` when `replicas` is greater than 1. The chart fails otherwise.

Liveness is served at `/healthz` and readiness at `/readyz`, both on `health.port` (default 8081).
