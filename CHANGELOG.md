# Changelog

All notable changes are listed here. The API (`stackyard.dev/v1alpha1`) may change incompatibly between releases.

## v0.1.0

Unreleased: this is the first alpha, and it is not tagged yet.

### Environments and resolution

- Environments are created from a `System`. Each component is pinned by `commit`, `ref`, `pullRequest`, or the System's `defaultRef`, and resolved to an exact commit and image digest.
- The image digest comes from the image tag (`sha-<commit>` by default, configurable with `imageTagTemplate`), or from an explicit `imageDigest`.
- Each resolved set of commits and digests is stored as an immutable `EnvironmentRevision`. The last five are kept.
- Pull request heads must be in the base repository. Fork PRs and `pull/` refs are refused.
- GitHub rate limits are handled, and an optional token raises the limit.
- Image lookups are limited to an allowlist of registries.

### Rendering and isolation

- Charts are rendered client-side with the Helm SDK and never installed by the manager. Hooks and `lookup` are not used.
- Rendered output is validated against an allowlist of kinds. Images must be pinned by digest.
- Each environment gets its own namespace, labelled for Pod Security `restricted`, with default-deny NetworkPolicies, a ResourceQuota and a LimitRange.
- Manifests are applied with server-side apply, as a per-environment ServiceAccount that can write only to that namespace.
- Charts receive a `stackyard` values key with the environment name, namespace, pinned image, and the names of their dependency bindings.

### Dependencies

- `postgres` classes provide a database and a login role per environment, with connection limits, optional template databases, and full teardown. Two modes are available: a shared CloudNativePG cluster, or any PostgreSQL reached through an admin connection Secret.
- `external` classes copy an admin Secret into the environment, with an egress allowlist.
- Each dependency is exposed to charts as a binding Secret.

### ChartPolicy

- A cluster-scoped `ChartPolicy` lets the charts of selected Systems render `ServiceAccount`, `Role`, `RoleBinding`, `ClusterRole` and `ClusterRoleBinding`. Each grant is bounded by an admin-written ceiling ClusterRole.
- `customKinds` let charts render named, namespaced custom resources, each checked by CEL rules.
- Removing or narrowing a policy revokes the objects it no longer allows.

### Preview ingress

- Off by default. With `preview.domain` set, charts may render an `Ingress` for their environment's preview host.
- The Ingress fence restricts hosts, backends, paths and annotations. Annotations are allowed only from an explicit list.
- Optional subdomains (`preview.subdomains`) allow exactly one extra DNS label in front of the preview host.

### Operations

- `ttl` expires an environment, with warning events 24 hours and 1 hour before expiry. `stackyard.dev/extend` restarts the clock, and `stackyard.dev/pinned` keeps an expired environment.
- `--max-environments` and per-class `maxEnvironments` cap the number of environments.
- `orphan-on-delete` leaves an environment's objects in place when it is deleted.
- Status conditions, events and `stackyard_*` Prometheus metrics report progress and failures.
- The chart runs two manager replicas by default, in active/standby mode with leader election.

### Install and release

- The Helm chart is the install path: `oci://ghcr.io/hotpathsystems/charts/stackyard`. It requires Kubernetes 1.32 or later.
- The CRDs are installed by the chart and kept on uninstall.
- `extraObjects` lets you install extra manifests with the release.
- Release images are multi-arch, signed with cosign, and include an SBOM and provenance. Released charts reference the image by digest.
