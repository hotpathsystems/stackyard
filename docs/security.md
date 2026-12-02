# Security

Status: v0.1 self-review. This describes what the controller does today, not a third-party audit. The design contract is [design/v0.1.md](design/v0.1.md); where a statement here names a flag or behaviour, the code is the authority.

## Threat model

**Who may create Environments.** Anyone with RBAC to create `Environment` (and `System`) objects in a team namespace. That is a trusted-but-fallible group: team members on a shared cluster, not the public. v0.1 does not defend against a hostile team member taking over the cluster, but it is built so a mistake or a malicious chart gets as little as possible. Untrusted (fork) pull requests are refused outright (`trust: Untrusted` is rejected; a fork PR is `Resolved=False/UntrustedNotSupported`).

**Charts are untrusted input.** The charts stackyard renders come from git repos that a System names. Anyone who can push to those repos, or who can pin a commit (see limitations), controls the manifests. The controller therefore never installs a chart as the manager: it renders client-side with the Helm SDK (no cluster access, `lookup` returns nothing, no hooks), validates the result, and applies it as a per-environment identity that can only touch its own namespace.

**The manager is the crown jewel.** It creates namespaces and RBAC bindings and impersonates every environment ServiceAccount. Its privileges are kept to the minimum that needs, and a ValidatingAdmissionPolicy confines what it may write even if it were compromised. It has no Secret access of its own.

**Out of scope for v0.1:** multi-tenancy against hostile tenants, node-level isolation (containers share the node kernel), denial of service beyond the per-environment quotas and caps, supply-chain attacks on the chart repos or images themselves, and anything about the dependencies' own security (CloudNativePG, the external services).

## Controls implemented

**Render allowlist and validation** (`internal/render`). Rendering fails the Environment (`Deployed=False/RenderRejected`) on: any hook; a kind outside the allowlist (exactly: Deployment, StatefulSet, Job, CronJob, Service, ConfigMap, Secret, PersistentVolumeClaim, PodDisruptionBudget, HorizontalPodAutoscaler); cluster-scoped objects; objects in another namespace; images not pinned by digest; `hostPath`, `hostNetwork`, `privileged`; `ServiceAccount`, `Role`, `RoleBinding`; `ExternalName` Services. The allowlist and the apply identity's ClusterRole are kept equal by a test.

**Per-environment apply identity.** Each environment namespace gets a `stackyard-apply` ServiceAccount bound (RoleBinding) to the `stackyard-env-apply` ClusterRole, which grants only the allowlisted kinds. Server-side apply runs through a client impersonating that account, so a chart can only create what that role allows, inside its own namespace.

**Namespace hardening.** Every environment namespace has Pod Security Admission `enforce: restricted`, a default-deny NetworkPolicy (ingress and egress) with allows only for same-namespace traffic, DNS to kube-system and the endpoints of the environment's own dependencies (CNPG pods on 5432, or the class's declared CIDRs and ports), plus a ResourceQuota and LimitRange. Environment A cannot reach environment B (checked by the e2e suite).

**Manager privileges.** The manager's ClusterRole is generated from the code's RBAC markers and is the minimum the reconciler needs, but it is not small: it can create, update and delete namespaces, create and update ServiceAccounts, RoleBindings, NetworkPolicies, ResourceQuotas and LimitRanges, and read Deployments, Systems and DependencyClasses cluster-wide. What keeps that bounded is not the Role but the admission policies below. `bind` is limited to the `stackyard-env-apply` ClusterRole and `impersonate` to ServiceAccounts named `stackyard-apply`, so it cannot bind `cluster-admin` or impersonate anyone else (e2e-tested). Leader election uses a namespaced Role on Leases in the release namespace (get, create, update), not a cluster-wide rule. The only cluster-wide read of CNPG is `get` on its three CRDs by name.

**Manager-scope admission policies** (chart `policies.install`, default on). `stackyard-manager-scope` denies the manager creating, updating or deleting namespaces, ServiceAccounts, RoleBindings, NetworkPolicies, ResourceQuotas or LimitRanges unless the namespace is named `sy-*` **and** carries the `stackyard.dev/environment-uid` label (for update and delete, the label must already be on the existing namespace; objects inside are judged by their namespace's label). A compromised manager therefore cannot touch kube-system, other teams' namespaces, or an `sy-*` namespace someone else created. `stackyard-manager-secrets` limits Secret writes to names matching `sy-<12 hex>-password`. Both fail closed (`failurePolicy: Fail`). They match the manager by ServiceAccount **name** in any namespace (`system:serviceaccount:*:<serviceAccount.name>`), so a release in a different namespace cannot silently disable them; the consequence is that the policies depend on that name: keep `serviceAccount.name` unique to the manager, and note that a same-named ServiceAccount elsewhere is also confined. Per-class separation of password Secrets (two environments using the same class) relies on manager logic, not on policy: the policy only checks the name pattern.

**Registry allowlist and SSRF dialer.** Image lookups go only to `--allowed-registries`. The HTTP dialer always refuses loopback, link-local and multicast addresses, and private ranges unless the registry host is allowlisted by name, checking the address actually dialed so redirects and token realms cannot reach internal services. Transport errors never appear in condition messages (only in the manager log).

**Secret handling.** Secrets are never cached (the manager reads them with the uncached API reader). Binding Secrets are written by the environment's own ServiceAccount and live only in its namespace. The manager can read other Secrets only where an admin granted a Role (CNPG cluster namespace, one named external Secret). Condition messages for non-provider errors are generic; details go to the log. The GitHub token and registry credentials are read from mounted files, never from flags or env.

**Postgres isolation.** Each environment gets its own database and login role (names derived from the environment UID, never from spec input), `REVOKE ALL ... FROM PUBLIC`, connection limits and timeouts, and no superuser, createdb, createrole, replication or bypassrls. Connections from the manager verify the server (`verify-full` against the cluster CA), and bindings hand clients `sslmode=verify-full` URIs plus the CA. Admission refuses to overcommit `max_connections`. Teardown drops the database, owned objects and role.

**Untrusted and fork PRs are refused.** Pull requests must have their head in the base repository, `pull/` refs are rejected (`InvalidRef`), and `trust: Untrusted` is rejected. Real fork isolation is the v0.3 workflow.

**Supply chain of stackyard itself.** CI actions are pinned by commit SHA with minimal `permissions`, `govulncheck` runs on every change, the release workflow builds the image from the tagged commit, signs it keylessly with cosign and attaches an SBOM and provenance, and released charts reference the image by digest.

## Known limitations

- **Fork-only commits can be pinned.** A `commit` pin (or a 40-hex `ref`) is not checked for belonging to the base repository. GitHub shares objects across a fork network, so a commit that exists only in a fork can be pinned by anyone allowed to create Environments. Mitigations: `pull/` refs refused, PR heads must be in the base repo, Environment creation is RBAC-gated. Treat Environment-create permission as permission to run any commit GitHub will serve for that repo.
- **CNPG namespace Secret read scope.** The generated role-password Secrets have unpredictable names, so the example Role lets the manager `get` every Secret in the CNPG cluster's namespace (writes are narrowed by the admission policy). Keep each shared cluster in a namespace of its own.
- **`pg_default_acl` is not cleaned.** After a template database is copied, default privileges for the template's old owner remain in the new database. They are inert for a role that creates nothing, but they are not removed.
- **Role timeouts are defaults.** `statement_timeout`, `lock_timeout` and `idle_in_transaction_session_timeout` are set on the role and a session may `SET` them again.
- **Caps are best effort.** `--max-environments` and class `maxEnvironments` are checked against the cache, so concurrent admissions can briefly overshoot. The postgres connection admission is locked per process: run one manager (leader election) per cluster.
- **NetworkPolicy needs a CNI that enforces it.** On a CNI that does not (or is misconfigured), the default-deny policies are silently inert and environments can talk to each other. The e2e suite checks this on kindnet only.
- **Limited drift correction.** An applied revision is not re-rendered: out-of-band edits to workload objects are corrected only when the revision changes or one of the Deployments disappears.
- **TTL precision.** `expiryTime` is anchored in whole seconds and expiry is event-driven (requeue at the next warning or expiry, at most 5 minutes apart), so deletion can lag the boundary by seconds, and longer if the manager is down. Pinned Environments never expire.
- **Registry redirects are not allowlisted.** Redirect and token-realm hosts are checked by the dialer (no internal addresses) but not by name, because registries legitimately redirect to CDN hosts.
- **`external` classes.** The source Secret is copied into the binding; rotation reaches the binding within 5 minutes but running pods keep their old values. A class's `egress` CIDRs apply to every environment namespace.
- **No audit trail beyond Kubernetes.** Who created what is in the Kubernetes audit log; stackyard adds Events and metrics but no separate record.
- **Alpha API.** v1alpha1 may break between releases; there is no automated migration.

## Verifying releases

Released images and charts are signed keylessly (cosign, GitHub OIDC) by the release workflow, which only runs for tags on `main` whose CI passed. Verify before use:

```sh
cosign verify \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github.com/Jacobbrewer1/stackyard/\.github/workflows/release\.yml@refs/tags/v' \
  ghcr.io/jacobbrewer1/stackyard@sha256:<digest>
```

The same works for `ghcr.io/jacobbrewer1/charts/stackyard@sha256:<digest>`. The digests are in the release notes.

## Install-time guards

The chart refuses `--allow-insecure-github` passed through `extraArgs` (use `github.allowInsecure`, which `NOTES.txt` warns about), validates `registry.allowedRegistries` entries as bare hostnames (no scheme, path or IP literal), and warns when the list differs from the default. Create and label the namespace (`pod-security.kubernetes.io/enforce=restricted`) before installing. The metrics endpoint is authenticated; the chart ships a `stackyard-metrics-reader` ClusterRole (`metrics.readerClusterRole`) which you bind to your scraper. No NetworkPolicy is shipped for the manager namespace.

## Reporting a vulnerability

Please use GitHub private vulnerability reporting on the repository rather than a public issue.
