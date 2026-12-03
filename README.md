# stackyard

stackyard is a Kubernetes controller that provisions isolated environments for multi-repo software systems. A **System** declares the components (Helm charts that live in git repos, plus an image each) and the dependencies they need. An **Environment** picks a git commit per component and a dependency class per dependency, and the controller turns that into a running, namespaced copy of the whole system.

For each Environment the controller resolves refs, pull requests and image tags to exact commits and image digests, provisions dependencies (a logical database on a shared CloudNativePG cluster or on a managed PostgreSQL such as Cloud SQL, or a pointer to an existing external service), renders the charts client-side, validates the output against an allowlist, and applies it into a dedicated, locked-down namespace. Environments expire on a TTL and are torn down completely, dependencies included. It is driven with plain `kubectl`.

## Status

**v0.1, alpha.** The API (`stackyard.dev/v1alpha1`) may change incompatibly between releases and there are no conversion webhooks before v1beta1, so an upgrade may mean deleting and recreating objects (release notes will say). Read [docs/security.md](docs/security.md) before pointing it at a shared cluster.

## Concepts

| Kind | Scope | Owned by | What it is |
|---|---|---|---|
| `DependencyClass` | cluster | platform admin | A way to satisfy a dependency: `postgres` (a database on a shared CloudNativePG cluster or, in direct mode, on any PostgreSQL) or `external` (a Secret, plus the egress to allow). |
| `System` | namespace (a team's) | the team | The components (repo, chart path, image) and dependencies (allowed classes) of one product. |
| `Environment` | same namespace as its System | the team | One instance of the System: a commit per component, a class per dependency, an optional `ttl`. |
| `EnvironmentRevision` | same namespace as its Environment | the controller | The immutable resolved result: commits and image digests only, never tags or branches. |
| `ChartPolicy` | cluster | platform admin | Lets the charts of selected Systems render RBAC objects (ServiceAccount, Role, RoleBinding, ClusterRole, ClusterRoleBinding) and namespaced custom resources fenced by CEL rules, up to a ceiling the admin writes. Without one, charts may render neither. |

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

## Charts that need RBAC: ChartPolicy

By default a chart may not render `ServiceAccount`, `Role`, `RoleBinding`, `ClusterRole` or `ClusterRoleBinding`: the Environment is refused with `Deployed=False/RenderRejected`. An app that watches pods needs them, so the platform admin can grant them per System with a cluster-scoped `ChartPolicy`, plus a **ceiling**: a ClusterRole holding the most any of those environments may grant. Kubernetes' own escalation check enforces it, because the environment's apply identity holds exactly the ceiling (and the base `stackyard-env-apply` kinds in its own namespace).

```yaml
# admin
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: stackyard-ceiling-game-backend            # must start with stackyard-ceiling-
  labels: {stackyard.dev/ceiling: "true"}
rules:
  - {apiGroups: [""], resources: [pods], verbs: [get, list, watch]}
---
apiVersion: stackyard.dev/v1alpha1
kind: ChartPolicy
metadata: {name: game-backend}
spec:
  selector:
    namespaces: [team-game]       # System namespaces
    systems: [shop]               # optional: only these Systems
  allowKinds: [ServiceAccount, ClusterRole, ClusterRoleBinding]   # any of the five
  ceilingClusterRole: stackyard-ceiling-game-backend              # required for anything but ServiceAccount
```

Several policies can match one System: their kinds are unioned, but two different ceilings are never merged (`Resolved=False/PolicyConflict`). A ceiling that does not exist is `Resolved=False/PolicyCeilingMissing`. All of these stop the environment and remove its grants.

**Developer workflow.** Cluster-scoped objects are shared by every environment, so name them with the prefix stackyard injects as `.Values.stackyard.clusterPrefix` (`<environment namespace>-`). `default ""` keeps the chart installable outside stackyard:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: {{ .Values.stackyard.clusterPrefix | default "" }}informer
rules: [{apiGroups: [""], resources: [pods], verbs: [get, list, watch]}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: {{ .Values.stackyard.clusterPrefix | default "" }}informer
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: {{ .Values.stackyard.clusterPrefix | default "" }}informer}
subjects: [{kind: ServiceAccount, name: informer, namespace: {{ .Values.stackyard.namespace }}}]   # only ServiceAccounts of the environment namespace
```

Namespaced Roles and RoleBindings need no prefix. A ClusterRole may not have an `aggregationRule` or `rbac.authorization.k8s.io/aggregate-to-*` labels. A RoleBinding may point at a Role in the namespace or a prefixed ClusterRole; a ClusterRoleBinding only at a prefixed ClusterRole. Subjects are only ServiceAccounts in the environment namespace. There are three outcomes:

| What happens | Condition |
|---|---|
| No policy covers the System, or it does not allow the kind | `Deployed=False/RenderRejected`: `ClusterRole not allowed for System team/shop; ask your platform admin to add it to a ChartPolicy` |
| The chart asks for more than the ceiling (for example `secrets` when the ceiling is pods read) | `Deployed=False/ApplyForbidden`, naming the refused object; retried every 30s; widening the ceiling fixes it |
| Within the ceiling | `Ready`; the cluster-scoped objects are deleted with the Environment (or when the chart drops them) |

Narrowing or deleting a policy takes effect at the next reconcile: the environment's applied RBAC objects of kinds no longer allowed are deleted (a `PolicyRevoked` Warning Event lists them), its grants are revoked and the chart is refused. A ceiling must carry the label `stackyard.dev/ceiling: "true"` and be plain (no wildcards, no `escalate`/`bind`/`impersonate`, no `nonResourceURLs`, no `aggregationRule`), otherwise `Resolved=False/PolicyCeilingInvalid`. Without the admission policies (`policies.install=false`) ChartPolicy grants cannot be written, and the Environment reports `Deployed=False/GrantsFailed`. See [examples/informer](examples/informer) and [docs/design/chart-policy.md](docs/design/chart-policy.md).

## Charts that need custom resources

A chart may render a namespaced custom resource (an `ExternalSecret`, a Traefik `IngressRoute`, an Agones `Fleet`) only if a ChartPolicy lists its kind under `customKinds`, and every object of that kind must pass the policy's CEL **rules**. The rules are the fence: stackyard knows nothing else about the kind, so write them as if the chart author were hostile.

```yaml
# admin: the ceiling must let the apply identity write the kind
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: stackyard-ceiling-secrets
  labels: {stackyard.dev/ceiling: "true"}
rules:
  - {apiGroups: [external-secrets.io], resources: [externalsecrets], verbs: [get, create, patch, delete]}
---
apiVersion: stackyard.dev/v1alpha1
kind: ChartPolicy
metadata: {name: shop-secrets}
spec:
  selector: {namespaces: [team-game]}
  ceilingClusterRole: stackyard-ceiling-secrets   # required with customKinds
  customKinds:
    - kind: external-secrets.io/v1/ExternalSecret  # group/version/Kind
      rules:                                       # all must be true
        - expression: "object.spec.secretStoreRef.kind == 'ClusterSecretStore' && object.spec.secretStoreRef.name == 'pr-envs'"
          message: "only the pr-envs ClusterSecretStore"
        - expression: "!has(object.spec.data) || object.spec.data.all(d, d.remoteRef.key.startsWith('pr-envs/' + system + '/'))"
          message: "remote keys must live under pr-envs/<system>/"
      ready: "has(object.status.conditions) && object.status.conditions.exists(c, c.type == 'Ready' && c.status == 'True')"
```

Ready-made presets for `ExternalSecret`, Traefik `IngressRoute` and Agones `Fleet` are in [examples/chartpolicy](examples/chartpolicy).

- **Variables:** `object` is the rendered object, with `metadata.namespace` already set to the environment namespace. The others are `environment`, `system` (`<namespace>/<name>`), `previewHost` and `previewDomain`; the last two are `""` when preview Ingress is off.
- **Errors:** a rule that errors (for example a missing field without `has()`) fails.
- **Rule failures:** each failing rule's `message` is shown as `Deployed=False/RenderRejected`.
- **Readiness:** `ready` decides when the Environment is `Ready`; it sees only `object` (the live object). Without it, an object is ready when it has no `Ready` condition or that condition is `True`. Set `ready` for kinds whose operator writes status after creation: the default treats an object with no conditions yet as ready.
- **Kinds that can't be allowed:**
  - Built-in groups (`*.k8s.io` except `*.x-k8s.io`, and `*.kubernetes.io`) and `stackyard.dev`, refused by the CRD.
  - Cluster-scoped kinds, and kinds whose CRD isn't installed. These are refused at render with the reason.
- **Conflicts and bad rules:**
  - The same kind in two matching policies is `Resolved=False/PolicyConflict`.
  - A rule that doesn't compile is `Resolved=False/PolicyRuleInvalid`.
  - Both stop the environment and revoke its grants.
- **Role guard:** a chart Role or ClusterRole may not name a custom kind's API group (or `*`). Otherwise pods could write those objects past the rules.
- **Changing a policy:**
  - Removing a kind deletes the environment's objects of that kind (`PolicyRevoked`).
  - Changing a kind's rules re-renders every environment. An object that now fails is reported, but stays until the chart is fixed or the kind is removed.

## Requirements

- Kubernetes **1.32 or newer**. stackyard relies on ValidatingAdmissionPolicy (GA in 1.30), CRD CEL validation including the `isCIDR`/`cidr()` library (on by default since 1.31, GA in 1.33) and CRD `selectableFields` (GA in 1.32). Minimum 1.32 (untested); CI tests 1.34 (kind) and 1.37 (envtest).
- A CNI that enforces `NetworkPolicy` (environment isolation depends on it).
- Helm 3.8 or newer to install the chart (OCI support).
- For `postgres` classes: a [CloudNativePG](https://cloudnative-pg.io) cluster with `enableSuperuserAccess: true` (tested with v1.30), or any PostgreSQL you can reach with an admin role that is a superuser or has `CREATEROLE` and `CREATEDB` (direct mode, below; tested with 17).
- Charts must be in GitHub repos reachable from the manager, and their images pinned by digest after resolution (the registry must be in the allowlist).

## Managed PostgreSQL (Cloud SQL, AlloyDB, RDS, ...)

A `postgres` class can use any PostgreSQL instead of an in-cluster CloudNativePG: set `connection` (an admin connection Secret) and `egress` (where pods reach the instance) instead of `clusterName` and `clusterNamespace`. Each Environment still gets its own database and role. The admin role needs `CREATEROLE` and `CREATEDB` (Cloud SQL's default `postgres` user has both) or superuser.

```sh
# Admin connection Secret, in a namespace of its own (see config/rbac/examples/direct-connection.yaml).
kubectl create ns cloudsql
kubectl -n cloudsql create secret generic cloudsql-admin \
  --from-literal=host=10.20.0.5 --from-literal=username=postgres --from-literal=password='...' \
  --from-literal=sslmode=verify-ca \
  --from-literal=ca.crt="$(gcloud sql instances describe my-instance --format='value(serverCaCert.cert)')"
kubectl apply -f config/rbac/examples/direct-connection.yaml   # edit namespace and Secret name first
```

```yaml
apiVersion: stackyard.dev/v1alpha1
kind: DependencyClass
metadata:
  name: cloudsql
spec:
  type: postgres
  postgres:
    connection: {secretName: cloudsql-admin, secretNamespace: cloudsql}
    egress:
      - {cidr: 10.20.0.5/32, ports: [5432]}
    connectionLimit: 10
    reserveConnections: 20
```

Admin Secret keys: `host`, `username`, `password`, `ca.crt` (required); `port` (default 5432), `database` (default `postgres`), `tlsServerName`, `sslmode` (`verify-full`, the default, or `verify-ca`).

- **Private IP with Cloud SQL's default per-instance CA:** `sslmode: verify-ca`. That certificate carries no name for the IP, so the chain is checked and the name is not.
- **A DNS name with a shared or customer-managed CA:** leave `sslmode` unset (`verify-full`) and use the DNS name as `host`; set `tlsServerName` if the manager must check another name than `host`.
- Pods connect with the same `host`, `port` and `ca.crt` (in the binding Secret) and the Secret's `sslmode`.
- PostgreSQL 15 or later: older servers are refused (`DependencyFailed`), because PUBLIC can create in the `public` schema of every existing database there and a non-owner admin cannot revoke it.
- Direct mode does not revoke PUBLIC's access to `postgres`, `template1` or your own databases (on a shared instance that would cut off other applications); `DependenciesReady` names every database the environment's role can still `CONNECT` to or create temp objects in. Revoke it as the instance owner (`REVOKE CONNECT, TEMPORARY ON DATABASE <name> FROM PUBLIC`) if nothing else needs it. Environments stay isolated from each other either way.
- `reserveConnections` must cover every connection that is not an environment role: your apps, the admin role and the provider's own (for example `cloudsqladmin`). `reserved_connections` (PostgreSQL 16+) is subtracted as well.
- A `template` must be `IS_TEMPLATE true` or owned by the admin role, and its owner must be one the admin role is a member of (`REASSIGN OWNED` needs it) and not a superuser.
- Keep `egress` CIDRs narrow: the database's address, never the pod or Service CIDR. Loopback and the IPv6 `::/80` block are rejected.
- See [docs/security.md](docs/security.md) for the other limits.

## Install

```sh
kubectl create ns stackyard-system
kubectl label ns stackyard-system pod-security.kubernetes.io/enforce=restricted
helm install stackyard oci://ghcr.io/hotpathsystems/charts/stackyard --version 0.1.0 -n stackyard-system
```

Create and label the namespace first so the manager never runs unrestricted. The chart is the only supported install path. It installs the CRDs (kept on uninstall), the manager and its RBAC, and the admission policies that confine the manager. The manager image is pinned by digest in released charts. See `deploy/helm/stackyard/values.yaml` for every setting: GitHub token Secret (`github.tokenSecret`), allowed registries, caps, quotas, timeouts, replicas and leader election.

Verify the signatures first (see [docs/security.md](docs/security.md#verifying-releases)). Two things the chart deliberately does not do:

- **Grant dependency access.** For each `postgres` (CNPG or direct) or `external` class a cluster admin applies a Role next to the dependency; copy and edit the examples in [`config/rbac/examples/`](config/rbac/examples).
- **Create a GitHub token.** Without `github.tokenSecret` GitHub is called unauthenticated (60 requests/hour). Create a Secret with key `token` and set the value.

CRDs are copied from `config/crd` by `make generate`. With `crds.install=false` you manage them yourself.

The manager runs two replicas by default, active/standby: only the leader-election winner reconciles, and the standby takes over within the lease (about 15s) if the leader dies. A PodDisruptionBudget keeps one up through node drains, and the replicas spread across nodes and zones where they can. Extra replicas add no throughput; raise `maxConcurrentReconciles` for that.

## Quickstart

Needs Docker, [kind](https://kind.sigs.k8s.io), kubectl and Helm. From a checkout:

```sh
hack/quickstart.sh        # or: make quickstart
```

It creates a kind cluster (`stackyard-quickstart`), builds and loads the manager image and a fake GitHub that serves the charts under `examples/`, installs the chart, applies `examples/shop` (a System of three components) in namespace `shop-demo`, waits for it to be Ready and prints `kubectl get environments -A`. This is the same script `make e2e` uses to set up its cluster, so CI exercises what you run. `kind delete cluster --name stackyard-quickstart` removes it.

## Development

`make help` lists the targets. `make fmt-check vet lint test helm-test` is the pre-push check, `make verify-generate` checks generated code, CRDs, RBAC and the chart copies are current, `make e2e` runs the kind suite (`make e2e-down` removes the cluster).

## More

- [docs/design/v0.1.md](docs/design/v0.1.md): the design contract.
- [docs/security.md](docs/security.md): threat model, controls and known limitations.
- [examples/](examples): the example Systems used by the quickstart and e2e suite.
- [CHANGELOG.md](CHANGELOG.md)

Apache License 2.0, see [LICENSE](LICENSE).
