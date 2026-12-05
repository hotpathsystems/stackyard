# Dependencies

**Audience:** cluster administrators who define DependencyClasses and grant the manager access to them, and application teams whose charts read the binding Secrets stackyard creates.

A dependency is something an environment needs that is not part of its own charts, such as a PostgreSQL database. stackyard provisions one per postgres dependency of an environment, or hands over a shared credential, and puts the connection details in a Secret that the environment's charts read. This page covers the three provider types. The worked example is [`examples/shop-pg`](../examples/shop-pg).

## The model

- A **System** declares named dependencies in `spec.dependencies`. Each has a `type` (`postgres` or `external`), a `defaultClass`, and the `allowedClasses` an environment may choose from.
- An **Environment** may pick a class for each dependency with `spec.dependencies.<name>.className`. If it picks none, the default applies.
- A **DependencyClass** is cluster-scoped. It holds the provider settings: where the database lives, how many connections a role may use, and so on. Only admins create these.
- For each environment, stackyard creates the binding Secret `<dependency name>-binding` in the environment's namespace. Charts read its name from `.Values.stackyard.bindings.<dependency name>`.
- Within one environment, every `postgres` dependency gets its own database and role, even when several point at the same cluster or instance. A System can declare `db` and `cache-db` and each gets its own. See [naming and upgrades](#naming-and-upgrades).

```yaml
apiVersion: stackyard.dev/v1alpha1
kind: System
metadata:
  name: shop-pg
spec:
  components:
    - name: checkout-api
      repo: stackyard-examples/shop-pg
      chartPath: charts/checkout-api
      image: registry.k8s.io/e2e-test-images/agnhost
      defaultRef: main
      needs: [postgres]
  dependencies:
    - name: postgres
      type: postgres
      defaultClass: pg-logical
      allowedClasses: [pg-logical]
```

```yaml
apiVersion: stackyard.dev/v1alpha1
kind: Environment
metadata:
  name: pg-a
spec:
  systemName: shop-pg
  ttl: 72h
  components:
    checkout-api:
      commit: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
      imageDigest: sha256:99c6b4bb4a1e1df3f0b3752168c89358794d02258ebebc26bf21c29399011a85
  dependencies:
    postgres: {className: pg-logical}
```

The Environment's `dependencies` map is keyed by the dependency name from the System. The `className` must be in that dependency's `allowedClasses`.

A DependencyClass has `spec.type` set to `postgres` or `external`, and exactly one matching block. Its optional `maxEnvironments` caps how many environments may use it at once; environments beyond the cap report `CapacityExceeded`.

The class used for each dependency is recorded in the Environment's status before the first call to the provider. Teardown uses that record, so it still knows what to remove if the class changes later. Progress appears in the `DependenciesReady` condition (see [operations.md](operations.md#conditions)).

## Which provider to use

| Provider | Use it when | Needs |
|---|---|---|
| `postgres`, CloudNativePG mode | You run a PostgreSQL cluster with the CloudNativePG operator. | The operator, and a Role in the cluster's namespace. |
| `postgres`, direct mode | You have a PostgreSQL 15 or later instance you can reach from the cluster, such as Cloud SQL, AlloyDB, RDS, or a self-managed server. | An admin connection Secret, a Role for it, and egress rules. |
| `external` | You want every environment to receive the same existing Secret, verbatim. | A Secret, a Role that lets the manager read it, and egress rules. |

## Postgres, CloudNativePG mode

In this mode, stackyard creates a database and a login role for each postgres dependency of an environment through the CloudNativePG `Database` and `DatabaseRole` resources.

### Prerequisites

1. The CloudNativePG operator is installed. Its CRDs must exist: `clusters`, `databases` and `databaseroles` in `postgresql.cnpg.io`.
2. A Cluster is Ready, and it has `spec.enableSuperuserAccess: true`. stackyard needs the superuser to harden and drop databases.
3. A cluster admin binds the Role in the cluster's namespace to the manager. Copy and edit [`config/rbac/examples/cnpg-cluster-namespace.yaml`](../config/rbac/examples/cnpg-cluster-namespace.yaml). It grants the manager:
   - `get`, `list`, `watch`, `create`, `update`, `patch` and `delete` on `databases` and `databaseroles`;
   - `get`, `list` and `watch` on `clusters`;
   - `get` on the cluster's superuser and CA Secrets by name;
   - `get`, `create` and `delete` on Secrets in that namespace, which stackyard needs for the generated password Secrets.

   Because the generated password Secrets have names that depend on each environment, the Role has to cover every Secret in the namespace. Keep a shared cluster in a namespace of its own, with nothing else in it.

The chart does not grant any of this.

### What is created for each environment

Each `postgres` dependency of an environment gets, in the cluster's namespace:

- a database and a login role named `sy_<12 hex>`;
- a `Database` and a `DatabaseRole` resource named `sy-<12 hex>`;
- a password Secret named `sy-<12 hex>-password`.

Treat these names as internal. Use the binding Secret, not these objects, from your charts.

### Naming and upgrades

The `<12 hex>` is the first 12 hex characters of the SHA-256 of the environment's UID, a NUL byte, and the dependency's name. It never depends on anything else a user can edit, and it is a valid PostgreSQL identifier and Kubernetes name whatever the dependency is called. Removing a dependency from the System, or changing its class so that it points elsewhere, drops only that dependency's database and role. Deleting the environment drops all of them. Changing a dependency's class while it points at the same cluster or instance keeps its database.

Environments created before this rule existed have one `postgres` dependency whose database, role and Secrets are named from the environment's UID alone. They keep those names: stackyard records on the environment's `status.dependencies` that a dependency uses the old names, and never changes that. Nothing is re-provisioned or dropped on upgrade. A dependency added to such an environment later gets the new, per-dependency names. If an environment had two `postgres` dependencies before the upgrade, they were sharing one database and role and still do; they are released together.

N `postgres` dependencies mean N roles, each with the class's `connectionLimit`, all counted against the instance's connection budget.

Rolling back to a release before this one is not supported once an environment has a dependency with per-dependency names: an older manager would address it by the legacy name, and would create or drop the wrong database. The `scopedNames` field in `status.dependencies` is written by stackyard and must not be edited. If the Environment CRD is not upgraded with the manager, stackyard refuses to record dependencies and reports `Environment CRD is missing status.dependencies[].scopedNames; upgrade the CRD`.

### Hardening

stackyard does the following for each database it creates:

- revokes all access to the database from `PUBLIC`;
- revokes `CONNECT` and `TEMPORARY` on `postgres`, `template1` and any template from `PUBLIC`;
- sets the role's statement, lock and idle-in-transaction timeouts from the class;
- makes the role own the `public` schema.

Each environment's database is private to its role.

### The DependencyClass

```yaml
apiVersion: stackyard.dev/v1alpha1
kind: DependencyClass
metadata:
  name: pg-logical
spec:
  type: postgres
  postgres:
    clusterName: shared-pg
    clusterNamespace: databases
    connectionLimit: 10
    statementTimeout: 30s
    lockTimeout: 10s
    idleInTransactionSessionTimeout: 60s
    reserveConnections: 20
```

| Field | Default | Meaning |
|---|---|---|
| `clusterName`, `clusterNamespace` | required together | The CloudNativePG Cluster. Set both, or use direct mode instead. |
| `connectionLimit` | `10` | Connections the environment's role may open at once. |
| `reserveConnections` | `10` | Connections kept free on the instance for everything else. |
| `statementTimeout` | unset | Role-level `statement_timeout`. A Go duration of at least 1ms, such as `30s`. |
| `lockTimeout` | unset | Role-level `lock_timeout`. |
| `idleInTransactionSessionTimeout` | unset | Role-level `idle_in_transaction_session_timeout`. |
| `poolerServiceName` | unset | Adds a `pooler-uri` key that points at this pooler Service. See [Pooler](#pooler). |
| `template` | unset | A database to copy when creating each dependency's database. See [Template databases](#template-databases). |
| `maxEnvironments` | unset | Cap on environments using this class. |

The cluster's `max_connections` and `superuser_reserved_connections` are read from the Cluster's PostgreSQL parameters. If `max_connections` is not set there, 100 is assumed; `superuser_reserved_connections` defaults to 3.

### Connection budget

Before creating a role, stackyard checks that the instance has room. The sum of the connection limits of every stackyard role, including the new one, must fit within:

```
max_connections - superuser_reserved_connections - reserveConnections
```

If it does not fit, the dependency reports `DependenciesReady=False` with reason `CapacityExceeded`, and the environment waits until the budget allows it. To make room, lower `connectionLimit` or `reserveConnections` on the class, raise `max_connections` on the cluster, or delete environments that use the instance.

Direct mode runs the same check using the instance's own `max_connections` and `superuser_reserved_connections`, and on PostgreSQL 16 or later also subtracts its `reserved_connections`.

### Timeouts

`dependencyTimeout` (default `5m`) bounds two waits. If the CloudNativePG resources are not applied in time, `DependenciesReady` reports `DependencyFailed`. If teardown cannot remove them in time, `Deprovisioned` reports `DependencyStuck`; see [Teardown and orphan-on-delete](#teardown-and-orphan-on-delete).

### Template databases

`template` names a database on the same cluster that stackyard copies when it creates an environment's database. Use it for extensions or seed schema that every environment needs.

- The template must exist and must be owned by a non-superuser role. stackyard hands the copy's objects over to the environment's role, which a superuser-owned template would block.
- Copies of one template run one at a time. While another environment's copy is still in progress, the dependency waits.
- A copy cannot start while the template has open connections. stackyard retries until it can.

### Pooler

`poolerServiceName` adds a `pooler-uri` key to the binding Secret. The URI points at `<poolerServiceName>.<clusterNamespace>.svc` and uses the same `verify-full` settings as `uri`. stackyard only references the pooler. Create the CloudNativePG Pooler yourself, in the cluster's namespace.

Egress from environment pods is opened to the cluster's pods and, when a pooler is set, to the pooler's pods.

### Binding keys

| Key | Value |
|---|---|
| `host` | Read-write Service of the cluster, `<cluster>-rw.<clusterNamespace>.svc`. |
| `port` | `5432`. |
| `dbname` | The environment's database. |
| `username` | The environment's role. |
| `password` | The role's password. |
| `uri` | A libpq URI with `sslmode=verify-full`. |
| `ca.crt` | The cluster's CA certificate. |
| `pooler-uri` | Only with `poolerServiceName`. |

## Postgres, direct mode

In direct mode, stackyard connects to a PostgreSQL instance with an admin connection and runs plain SQL. It needs no operator. The instance can be any PostgreSQL 15 or later that the cluster can reach, including managed services such as Cloud SQL, AlloyDB and RDS.

### The admin Secret

Create a Secret that holds the admin connection. stackyard reads it on every reconcile, so a rotated password takes effect at the next reconcile.

| Key | Required | Default | Meaning |
|---|---|---|---|
| `host` | yes | | Address of the instance. |
| `username` | yes | | Admin role. Must be a superuser, or have both `CREATEROLE` and `CREATEDB`. |
| `password` | yes | | Admin password. |
| `ca.crt` | yes | | CA certificate that signed the server certificate. |
| `port` | no | `5432` | |
| `database` | no | `postgres` | Database to connect to for administration. |
| `tlsServerName` | no | the `host` value | Name to check against the server certificate. |
| `sslmode` | no | `verify-full` | `verify-full`, or `verify-ca` (checks the chain only). |

```sh
kubectl create namespace cloudsql
kubectl -n cloudsql create secret generic cloudsql-admin \
  --from-literal=host=<instance-address> \
  --from-literal=username=<admin-user> \
  --from-literal=password=<admin-password> \
  --from-file=ca.crt=<path-to-ca.pem> \
  --from-literal=sslmode=verify-ca
```

Use a namespace for this Secret that holds nothing else. stackyard creates each dependency's password Secret, named `sy-<12 hex>-password`, in the same namespace.

### Privileges

- The admin role must be a superuser, or have `CREATEROLE` and `CREATEDB`. A managed service's default administrative user usually has the second set.
- The instance must run PostgreSQL 15 or later. Before 15, `PUBLIC` could create objects in the `public` schema of every database, and an admin who does not own the database cannot revoke that.

### RBAC

A cluster admin binds a Role in the Secret's namespace to the manager. Copy and edit [`config/rbac/examples/direct-connection.yaml`](../config/rbac/examples/direct-connection.yaml). It grants `get` on the admin Secret by name, and `get`, `create`, `patch` and `delete` on Secrets in that namespace. The chart's `stackyard-manager-secrets` policy then limits writes to Secrets named `sy-<12 hex>-password`.

### Egress

Every environment namespace is default-deny. List the instance's address in the class, or environment pods cannot connect:

```yaml
apiVersion: stackyard.dev/v1alpha1
kind: DependencyClass
metadata:
  name: cloudsql-logical
spec:
  type: postgres
  postgres:
    connection:
      secretName: cloudsql-admin
      secretNamespace: cloudsql
    egress:
      - cidr: <instance-address>/32
        ports: [5432]
    connectionLimit: 10
    reserveConnections: 10
```

Each egress entry is a CIDR with 1 to 16 TCP ports. The CIDR must not be `/0` and must not overlap `169.254.0.0/16`, `fe80::/10`, `127.0.0.0/8` or `::/80`. Private ranges such as `10.0.0.0/8` are allowed. Direct mode requires a non-empty `egress`. Use the address that pods can reach, which is the instance's private address when it has one.

### What is created for each environment

For each `postgres` dependency:

- a role named `sy_<12 hex>`, created with a SCRAM-SHA-256 verifier so the password never appears in SQL, and marked with a comment that records the environment;
- a database named `sy_<12 hex>` owned by that role;
- the password Secret `sy-<12 hex>-password`, in the admin Secret's namespace.

The names follow the rule in [naming and upgrades](#naming-and-upgrades).

stackyard refuses to adopt a role or database that it did not create, and it refuses to drop one it did not create. A name collision is reported as a failure, not overwritten.

The database is hardened the same way as in CloudNativePG mode, with one difference: on a shared instance, `postgres` and `template1` are left as they are. See the next section.

### PUBLIC access and shared instances

Other databases on the instance may still grant `CONNECT` to `PUBLIC`. stackyard leaves them alone, because they may belong to other applications. Isolation between environments does not depend on this. When `PUBLIC` can still connect to other databases, the `DependenciesReady` condition is `True` with a note that names them, for example:

```
PUBLIC can still CONNECT to (or create temp objects in) databases on the instance besides the environment's own (...); if no other application needs that, revoke it as the instance owner (REVOKE CONNECT, TEMPORARY ON DATABASE <name> FROM PUBLIC)
```

If no other application needs that access, the instance owner can revoke it with the command in the note. If other databases on the instance need the default access, give stackyard a dedicated instance instead.

### Rotation

- **Admin password:** update the admin Secret. The next reconcile uses the new password. No environment is affected.
- **Environment passwords:** each is generated once and kept in its `sy-<12 hex>-password` Secret, and it is reused on later reconciles. When the binding Secret changes, the `stackyard.dev/source-hash` annotation on it changes, but running pods are not restarted.

### Provisioning concurrency

stackyard provisions one environment at a time per instance, because admission checks and template copies must not interleave. The lock is in one manager process, so run one stackyard install per instance. Leader election already keeps a single manager active in a cluster.

### Binding keys

| Key | Value |
|---|---|
| `host`, `port` | From the admin Secret. |
| `dbname`, `username` | The environment's database and role. |
| `password` | The role's password. |
| `uri` | A libpq URI with the admin Secret's `sslmode`. |
| `ca.crt` | The CA certificate from the admin Secret. |

Templates are supported in direct mode too, through `template` on the class. They follow the same rules as [Template databases](#template-databases).

## External

An `external` dependency copies one existing Secret into each environment's binding Secret, with every key unchanged.

```yaml
apiVersion: stackyard.dev/v1alpha1
kind: DependencyClass
metadata:
  name: staging-db
spec:
  type: external
  external:
    secretName: staging-db
    secretNamespace: stackyard-system
    egress:
      - cidr: 10.20.30.0/24
        ports: [5432]
```

- The manager needs `get` on that one Secret. Copy and edit [`config/rbac/examples/external-secret.yaml`](../config/rbac/examples/external-secret.yaml), one Role per class.
- Every environment receives the same credentials. stackyard creates nothing per environment, so isolation between environments is up to the application.
- There is nothing to tear down on the provider side. The binding Secret goes with the environment's namespace.
- `egress` is optional. Without it, environment pods cannot reach the dependency. The rules are the same as for direct mode.

## Binding Secret keys by provider

| Key | CloudNativePG | Direct | External |
|---|---|---|---|
| `host` | yes | yes | copied |
| `port` | yes | yes | copied |
| `dbname` | yes | yes | copied |
| `username` | yes | yes | copied |
| `password` | yes | yes | copied |
| `uri` | yes (`verify-full`) | yes | copied |
| `ca.crt` | yes | yes | copied |
| `pooler-uri` | only with `poolerServiceName` | no | copied |

For external dependencies, the keys are whatever the source Secret contains.

## Using a binding in a chart

A chart reads the binding Secret's name from `.Values.stackyard.bindings.<dependency name>`. The worked example, from [`examples/shop-pg/charts/checkout-api/templates/deployment.yaml`](../examples/shop-pg/charts/checkout-api/templates/deployment.yaml), reads each value from the Secret and mounts the CA certificate:

```yaml
{{- $binding := .Values.stackyard.bindings.postgres -}}
...
env:
  {{- range $key, $var := dict "uri" "DATABASE_URI" "host" "PGHOST" "port" "PGPORT" "dbname" "PGDATABASE" "username" "PGUSER" "password" "PGPASSWORD" }}
  - name: {{ $var }}
    valueFrom:
      secretKeyRef: {name: {{ $binding | quote }}, key: {{ $key | quote }}}
  {{- end }}
  - {name: PGSSLROOTCERT, value: /etc/pgca/ca.crt}
volumeMounts:
  - {name: pgca, mountPath: /etc/pgca, readOnly: true}
...
volumes:
  - name: pgca
    secret:
      secretName: {{ $binding | quote }}
      items: [{key: ca.crt, path: ca.crt}]
```

Notes for chart authors:

- The URIs use `sslmode=verify-full`. libpq must be given the CA certificate, either through `PGSSLROOTCERT` as above or through `sslrootcert` in the connection string.
- Read values from the Secret with `secretKeyRef`, not by copying them into your own ConfigMap or chart values.
- Pods are not restarted when the binding Secret is rotated. Restart them yourself after a rotation if they read it only at startup.
- Do not create a Secret named `<dependency name>-binding` in your chart. stackyard creates it. See [writing-charts.md](writing-charts.md) for what charts may render.

## Teardown and orphan-on-delete

When an environment is deleted, stackyard removes what it created for each dependency. For CloudNativePG mode, it deletes the `Database` and `DatabaseRole` resources, and the operator's delete reclaim policy removes the database and role. For direct mode, it drops the database and role it created. For external dependencies there is nothing to remove, because stackyard created nothing.

Teardown waits up to `dependencyTimeout` for each dependency. If a dependency cannot be removed in that time, the environment's `Deprovisioned` condition becomes `DependencyStuck`. The message names the dependency and says what to do. Two ways forward:

1. **Fix the cause.** For example, restore the instance, restore the admin Secret, or grant the manager access it lost. The manager retries.
2. **Orphan the dependency** with `stackyard.dev/orphan-on-delete=true`. See [operations](operations.md#stuck-teardown).

For more on the conditions and events, see [operations.md](operations.md).
