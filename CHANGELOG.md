# Changelog

All notable changes are listed here. The API (`stackyard.dev/v1alpha1`) may change incompatibly between releases.

## Unreleased

- **Fixes:** an unknown git ref (GitHub answers 422 on the commits endpoint) is now `Resolved=False/RefNotFound` with the 5-minute retry instead of `ResolveFailed` with exponential backoff that burned rate limit; an optimistic-lock conflict on the status patch requeues quietly instead of logging an error and incrementing `reconcile_errors_total{reason="StatusPatch"}`.
- **Caps tie-break:** caps admit Environments oldest first by `creationTimestamp`, which has one-second resolution; Environments created in the same second are ordered by UID, so they are not necessarily admitted in creation order.
- **Event-driven guardrail repair:** the manager now watches NetworkPolicies, ResourceQuotas, LimitRanges, RoleBindings and ServiceAccounts in environment namespaces (label-scoped cache) and restores a deleted or edited guardrail within seconds instead of at the next resync; guardrail objects now carry `stackyard.dev/environment-uid`. New `GuardrailWatchList` reconcile-error reason.
- **ChartPolicy** (v0.2 preview): a cluster-scoped `ChartPolicy` lets the charts of selected Systems render `ServiceAccount`, `Role`, `RoleBinding`, `ClusterRole` and `ClusterRoleBinding`, bounded by an admin-written ceiling ClusterRole that the environment's apply identity holds exactly. New values-contract entry `stackyard.clusterPrefix`; new conditions `Resolved=False/PolicyConflict` and `PolicyCeilingMissing`, `Deployed=False/ApplyForbidden`; inventory, prune and teardown now cover cluster-scoped objects. The default is unchanged: no policy means RBAC kinds stay refused. See [docs/design/chart-policy.md](docs/design/chart-policy.md).
- **ChartPolicy review hardening:** ceilings must be labelled `stackyard.dev/ceiling=true` and plain (`PolicyCeilingInvalid`); conflicting, missing or invalid policies fail closed; narrowing a policy deletes the chart's now-disallowed RBAC objects; the manager's bindings are pinned to the `stackyard-apply` ServiceAccount of the right namespace; the manager's unrestricted `bind` lives in its own ClusterRole, installed only with `policies.install=true`; new `stackyard-env-sa` role splits ServiceAccount writes from Role writes; cluster-scoped objects of other owners are never taken over (`ClusterObjectConflict`); `ApplyForbidden` retries on a timer and wakes when the ceiling changes.
- **Manager RBAC changed:** `bind` is now granted on all ClusterRoles (ceilings cannot be named in advance) and the manager can create, update and delete ClusterRoleBindings and delete ClusterRoles. The new `stackyard-manager-rbac` ValidatingAdmissionPolicy is what keeps `bind` from being cluster-admin, so `policies.install=false` is now more dangerous than before. New `stackyard-apply-scope` policy confines every environment's apply identity to cluster RBAC with its own prefix.

## v0.1.0 (unreleased)

First alpha.

- **API** (M0, M1): `System`, `DependencyClass`, `Environment` and `EnvironmentRevision` in `stackyard.dev/v1alpha1`, with CEL validation, `selectableFields` and an immutable Revision spec.
- **Deploy pipeline** (M2): charts are fetched from GitHub at an exact commit, rendered client-side with the Helm SDK, validated against a kind allowlist and applied with server-side apply as a per-environment impersonated ServiceAccount into a dedicated namespace (Pod Security `restricted`, default-deny NetworkPolicies, quota and limits). Manager RBAC is minimal and confined to `sy-*` by ValidatingAdmissionPolicies. Kind e2e suite with a fake GitHub and the `examples/` systems.
- **Resolution** (M3): `commit`, `ref`, `pullRequest` and image-tag resolution to commits and digests, with GitHub rate-limit handling, a registry allowlist and SSRF-safe dialer, and immutable Revisions (last 5 kept).
- **Dependencies** (M4): `postgres` classes (a logical database and role per environment on a shared CloudNativePG cluster, with connection admission, template databases and full teardown) and `external` classes (Secret copy plus egress allowlist). Teardown is crash-safe, recorded in `status.dependencies`.
- **Lifecycle and caps** (M5): `ttl` with expiry warnings, `stackyard.dev/extend` and `stackyard.dev/pinned` annotations, `--max-environments` and per-class `maxEnvironments`, `stackyard_*` metrics.
- **Release** (M6): Helm chart as the single supported install path (`deploy/helm/stackyard`, CRDs included and kept on uninstall), `hack/quickstart.sh`, `docs/security.md`, a tag-triggered release workflow (multi-arch image, cosign signature, SBOM and provenance, chart pushed to GHCR) and an e2e CI job. The kustomize overlays under `config/` were removed; `config/crd`, `config/rbac` and `config/policy` remain as the generated or hand-written sources the chart is built from (`make generate`).

Known limitations are listed in [docs/security.md](docs/security.md).
