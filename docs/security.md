# Security

**Audience:** cluster administrators deciding whether to run stackyard and how to configure it.

This page describes what the controller enforces and what it leaves to you. It is not a third-party audit. To report a vulnerability, see [SECURITY.md](../SECURITY.md).

## Threat model

**Who may create Environments.** Anyone with RBAC to create `Environment` and `System` objects in a team namespace. Treat them as trusted but fallible: team members on a shared cluster, not the public. stackyard does not defend against a hostile team member taking over the cluster. It is built so that a mistake or a malicious chart can reach as little as possible. Fork pull requests are refused: `trust: Untrusted` is rejected, and a fork PR gets `Resolved=False/UntrustedNotSupported`.

**Charts are untrusted input.** The charts come from git repositories that a System names. Anyone who can push to those repositories, or pin a commit (see [known limitations](#known-limitations)), controls the manifests. stackyard never installs a chart as the manager. It renders the chart client-side with the Helm SDK (no cluster access, `lookup` returns nothing, hooks are refused), validates the output, and applies it as a per-environment identity that can only write to its own namespace.

**The manager is the crown jewel.** It creates namespaces and RBAC bindings and impersonates each environment's ServiceAccount. Its permissions are kept small, and admission policies confine what it can write even if it were compromised. It has no Secret access of its own.

**Out of scope:** multi-tenancy against hostile tenants, node-level isolation (containers share the node kernel), denial of service beyond the per-environment quotas and caps, supply-chain attacks on chart repositories or images, and the security of the dependencies themselves (CloudNativePG, external services).

## Controls

### Render validation

Rendering fails the Environment with `Deployed=False/RenderRejected` when the output contains any of the following:

- a Helm hook;
- a kind outside the allowlist: `Deployment`, `StatefulSet`, `Job`, `CronJob`, `Service`, `ConfigMap`, `Secret`, `PersistentVolumeClaim`, `PodDisruptionBudget`, `HorizontalPodAutoscaler`;
- a cluster-scoped object, or an object in another namespace;
- an image not pinned by digest;
- `hostPath`, `hostNetwork`, `hostPID`, `hostIPC`, `hostPort`, `privileged`, privilege escalation, or added capabilities;
- a projected ServiceAccount token, or a Secret of the ServiceAccount-token type;
- a Service of any type other than `ClusterIP`, or one that sets `externalIPs` or `loadBalancerIP`;
- an RBAC kind (`ServiceAccount`, `Role`, `RoleBinding`, `ClusterRole`, `ClusterRoleBinding`) unless a ChartPolicy allows it. See [chart-policy.md](chart-policy.md).

An `Ingress` is refused unless preview Ingress is on, and then it is accepted only inside a fence. See [preview-ingress.md](preview-ingress.md).

### Per-environment apply identity

Each environment namespace has a `stackyard-apply` ServiceAccount, bound to the `stackyard-env-apply` ClusterRole. That role grants only the allowlisted kinds. Server-side apply runs through a client that impersonates this account, so a chart can create only what the role allows, and only inside its own namespace.

### Namespace hardening

Every environment namespace has:

- Pod Security Admission `enforce: restricted`;
- a default-deny NetworkPolicy for ingress and egress, with allows for same-namespace traffic, DNS, the environment's own dependencies, and the ingress controller (the last only while preview Ingress is on);
- a ResourceQuota and a LimitRange.

Environment A cannot reach environment B. The e2e suite checks this. The default-deny policies only work on a CNI that enforces NetworkPolicy (see [known limitations](#known-limitations)).

### Manager privileges

The manager's ClusterRole is generated from the code's RBAC markers. It is the minimum the reconciler needs, but it is not small. What bounds it:

- `impersonate` is granted only on ServiceAccounts named `stackyard-apply`.
- `bind` is granted on `stackyard-env-apply`. With `policies.install=true` (the default), the manager also has `bind` on any ClusterRole, because a ceiling cannot be named in advance. The `stackyard-manager-rbac` policy then limits what it may write. The roleRef must be one of stackyard's own roles or a `stackyard-ceiling-*` ClusterRole. The only subject must be the `stackyard-apply` ServiceAccount of the namespace the binding serves. Cluster-scoped bindings must be named `<sy-namespace>-ceiling` or `<sy-namespace>-rbac-writer`. This is what stops the manager binding `cluster-admin`.
- It reads Deployments, Systems, DependencyClasses and ChartPolicies cluster-wide, and reads ClusterRoles and ClusterRoleBindings for the ceiling check and teardown sweep.
- It holds `get` on the three CloudNativePG CRDs, by name.
- Leader election uses a namespaced Role on Leases in the release namespace.
- It has no Secret access of its own (see [Secrets](#secrets)).

### Admission policies

With `policies.install=true` (the default), the chart installs five ValidatingAdmissionPolicies, each with `failurePolicy: Fail`:

- **`stackyard-manager-scope`.** The manager may create, update or delete namespaces, ServiceAccounts, RoleBindings, NetworkPolicies, ResourceQuotas and LimitRanges only in `sy-*` namespaces that carry the `stackyard.dev/environment-uid` label. A compromised manager cannot touch `kube-system`, other teams' namespaces, or an `sy-*` namespace someone else created.
- **`stackyard-manager-secrets`.** The manager may write Secrets only with names matching `sy-<12 hex>-password`.
- **`stackyard-manager-rbac`.** The rules for the manager's RBAC writes described above.
- **`stackyard-apply-scope`.** Each environment's apply identity may write ClusterRoles and ClusterRoleBindings only with names starting `<its own namespace>-`, and may bind only ServiceAccounts of its own namespace. This is the backstop for render validation.
- **`stackyard-preview-ingress`.** Fences Ingress writes by any user in an environment namespace, including people with namespace RBAC. It is installed whether or not previews are on. With no preview domain, every Ingress in an environment namespace is refused.

The manager-scope, secrets and RBAC policies match the manager by ServiceAccount name in any namespace (`system:serviceaccount:*:<serviceAccount.name>`), so a release installed elsewhere cannot silently bypass them. Keep `serviceAccount.name` unique to the manager. A ServiceAccount with the same name in another namespace is confined by the same policies.

Per-class separation of password Secrets (two environments on the same class) comes from the manager's logic, not the policy. The policy checks only the name pattern.

With `policies.install=false`, none of these policies are installed, the manager's unrestricted `bind` is not granted, and ChartPolicy grants fail. Turning the policies off removes the confinement described above.

### ChartPolicy

With no ChartPolicy, RBAC kinds and custom kinds are refused. A ChartPolicy is cluster-scoped and written by an admin. It lets the charts of selected Systems render a subset of the RBAC kinds and namespaced custom resources, bounded by an admin-written ceiling ClusterRole. The API server's escalation check enforces the ceiling, not stackyard. Rules, the ceiling requirements and revocation are in [chart-policy.md](chart-policy.md).

### Secrets

- Secrets are never cached. The manager reads them with the uncached API reader.
- Binding Secrets are written by the environment's own ServiceAccount and live only in its namespace.
- The manager reads other Secrets only where an admin has granted a Role: the CloudNativePG cluster namespace, one named external Secret, or the namespace of a direct-mode admin Secret.
- Condition messages for unexpected errors are generic. Details go to the manager log.
- The GitHub token and registry credentials are read from mounted files, never from flags or environment variables.

### Dependencies

- **Postgres, CloudNativePG mode.** Each environment gets its own database and login role, with names derived from the environment UID, never from spec input. PUBLIC is revoked from the database, the role has connection limits and timeouts, and it has no superuser, createdb, createrole, replication or bypassrls. The manager verifies the server certificate (`verify-full` against the cluster CA), and admission refuses to overcommit `max_connections`. Teardown drops the database and the role.
- **Postgres, direct mode.** The same isolation, with the admin connection Secret as the trust anchor. The admin role's requirements and the non-superuser caveats are in [dependencies.md](dependencies.md).
- **external.** Copies one admin Secret into the environment's binding. Egress is limited to the CIDRs and ports the class declares.

Details of each provider are in [dependencies.md](dependencies.md).

### Registry and GitHub access

- Image lookups go only to the hosts in `--allowed-registries`.
- The HTTP dialer always refuses loopback, link-local and multicast addresses, and private ranges unless the registry host is allowlisted by name. It checks the address actually dialed, so a redirect or token realm cannot reach an internal service.
- Transport errors never appear in condition messages. They go to the manager log only.
- `pull/` refs are refused. Use `pullRequest` instead.

### stackyard's own supply chain

CI actions are pinned by commit SHA, with `contents: read` as the workflow permission, and `govulncheck` runs in CI. The release workflow builds the image from the tagged commit, signs it keylessly with cosign, and attaches an SBOM and provenance. Released charts reference the image by digest.

#### Verifying releases

Released images and charts are signed keylessly (cosign, GitHub OIDC) by the release workflow, which runs only for tags on `main` whose CI passed. Verify before use:

```sh
cosign verify \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github.com/hotpathsystems/stackyard/\.github/workflows/release\.yml@refs/heads/main$' \
  ghcr.io/hotpathsystems/stackyard@sha256:<digest>
```

The same works for `ghcr.io/hotpathsystems/charts/stackyard@sha256:<digest>`. The digests are in the release notes.

## Known limitations

- **ChartPolicy grants real RBAC.** A policy gives the environment's own pods whatever the charts bind within the ceiling. The apply identity holds the ceiling itself for the life of the environment, for example cluster-wide pod read. Anyone who can create Environments of a selected System, or pin a commit of its charts, can use it. Choose ceilings as if the least-trusted team member would hold them, and do not select Systems whose charts run code from fork PRs.
- **Custom kinds are only as safe as their rules.** stackyard knows nothing about a custom kind beyond the policy's CEL rules. An `ExternalSecret` rule that does not pin the store and key prefix lets a chart read any secret the store can reach. A Traefik `IngressRoute` whose `match` is not pinned to the preview host can claim any host. A pod template inside a custom resource skips stackyard's image-digest and hostPath checks. Pod Security `restricted` still applies to those pods, and stackyard refuses the apply identity's ServiceAccount name anywhere in a custom object, but other pod-template checks depend on your rules. See [chart-policy.md](chart-policy.md).
- **Fork-only commits can be pinned.** A `commit` pin, or a 40-hex `ref`, is not checked for membership in the base repository. GitHub shares objects across a fork network, so a commit that exists only in a fork can be pinned by anyone allowed to create Environments. Treat Environment-create permission as permission to run any commit GitHub will serve for that repository.
- **No isolation for fork PRs.** Fork PRs are refused, not isolated. Do not treat Environments as a sandbox for untrusted code.
- **Ceiling changes.** Ceiling ClusterRoles labelled `stackyard.dev/ceiling=true` are watched, so a change wakes the affected Environments. A 30-second poll is the backstop. Narrowing a ceiling does not shrink what already-applied objects hold.
- **CloudNativePG namespace Secret read scope.** The generated role-password Secrets have unpredictable names, so the example Role lets the manager `get` every Secret in the cluster's namespace. Writes are narrowed by the admission policy. Keep each shared cluster in a namespace of its own.
- **Direct mode and PUBLIC.** Direct mode does not revoke PUBLIC's `CONNECT` and `TEMPORARY` on `postgres`, `template1`, or databases it does not own. This is by design, because on a shared managed instance the admin may own those databases. Environment roles can therefore connect to those databases, but not to other environments' databases, and they can do nothing there beyond what PUBLIC already has. stackyard names those databases in the `DependenciesReady` condition. Revoke access as the instance owner if no other application needs it.
- **Direct mode and the admin role.** The admin role stays a member of every environment role, so its credentials are as sensitive as the instance. Changing the admin Secret to a different non-superuser role also affects roles created by the old admin. Full list in [dependencies.md](dependencies.md).
- **Admin sessions ignore the environment's `search_path`.** Every admin connection sets `search_path=pg_catalog,pg_temp` as a startup parameter, and the manager's SQL is schema-qualified. A pooler in front of an admin connection must pass startup parameters through.
- **Egress CIDRs.** `egress` on `external` and `postgres` classes rejects `/0`, link-local, loopback and `::/80`. Keep CIDRs narrow, for example the database's address. Never use the pod or Service CIDR, because that would open every environment to every other.
- **Role timeouts are defaults.** `statement_timeout`, `lock_timeout` and `idle_in_transaction_session_timeout` are set on the role, and a session may `SET` them again.
- **`pg_default_acl` is not cleaned.** After a template database is copied, default privileges for the template's old owner remain in the new database. They do nothing for a role that creates nothing, but they are not removed.
- **Caps are best effort.** `--max-environments` and a class's `maxEnvironments` are checked against the cache, so concurrent admissions can briefly overshoot. Postgres connection admission is locked per process. Run one active manager per cluster (leader election handles failover).
- **NetworkPolicy needs an enforcing CNI.** On a CNI that does not enforce NetworkPolicy, or is misconfigured, the default-deny policies are silently inert and environments can reach each other. The e2e suite checks this on kindnet only.
- **Limited drift correction.** Guardrails (NetworkPolicies, ResourceQuota, LimitRange, the apply ServiceAccount and its RoleBindings) are repaired within seconds when deleted, and in-place edits to their content are reverted at once. An applied revision is not re-rendered. Out-of-band edits to workload objects are corrected only when the revision changes or a Deployment disappears.
- **TTL precision.** Expiry is event-driven, with requeues at most 5 minutes apart. Deletion can lag the boundary by seconds, and longer if the manager is down. Pinned Environments never expire.
- **Registry redirects are not allowlisted.** Redirect and token-realm hosts are checked by the dialer (no internal addresses) but not by name, because registries legitimately redirect to CDN hosts.
- **external classes.** Rotation of the source Secret reaches the binding within 5 minutes, but running pods keep their old values until they restart. A class's `egress` CIDRs apply to every environment namespace.
- **No audit trail beyond Kubernetes.** Who created what is in the Kubernetes audit log. stackyard adds Events and metrics, but no separate record.
- **Alpha API.** `v1alpha1` may change incompatibly between releases, and there is no automated migration.
