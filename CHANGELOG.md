# Changelog

All notable changes are listed here. The API (`stackyard.dev/v1alpha1`) may change incompatibly between releases.

## v0.1.0 (unreleased)

First alpha.

- **API** (M0, M1): `System`, `DependencyClass`, `Environment` and `EnvironmentRevision` in `stackyard.dev/v1alpha1`, with CEL validation, `selectableFields` and an immutable Revision spec.
- **Deploy pipeline** (M2): charts are fetched from GitHub at an exact commit, rendered client-side with the Helm SDK, validated against a kind allowlist and applied with server-side apply as a per-environment impersonated ServiceAccount into a dedicated namespace (Pod Security `restricted`, default-deny NetworkPolicies, quota and limits). Manager RBAC is minimal and confined to `sy-*` by ValidatingAdmissionPolicies. Kind e2e suite with a fake GitHub and the `examples/` systems.
- **Resolution** (M3): `commit`, `ref`, `pullRequest` and image-tag resolution to commits and digests, with GitHub rate-limit handling, a registry allowlist and SSRF-safe dialer, and immutable Revisions (last 5 kept).
- **Dependencies** (M4): `postgres` classes (a logical database and role per environment on a shared CloudNativePG cluster, with connection admission, template databases and full teardown) and `external` classes (Secret copy plus egress allowlist). Teardown is crash-safe, recorded in `status.dependencies`.
- **Lifecycle and caps** (M5): `ttl` with expiry warnings, `stackyard.dev/extend` and `stackyard.dev/pinned` annotations, `--max-environments` and per-class `maxEnvironments`, `stackyard_*` metrics.
- **Release** (M6): Helm chart as the single supported install path (`deploy/helm/stackyard`, CRDs included and kept on uninstall), `hack/quickstart.sh`, `docs/security.md`, a tag-triggered release workflow (multi-arch image, cosign signature, SBOM and provenance, chart pushed to GHCR) and an e2e CI job. The kustomize overlays under `config/` were removed; `config/crd`, `config/rbac` and `config/policy` remain as the generated or hand-written sources the chart is built from (`make generate`).

Known limitations are listed in [docs/security.md](docs/security.md).
