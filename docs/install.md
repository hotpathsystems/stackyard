# Install and configure stackyard

**Audience:** cluster administrators who install the stackyard manager, configure it, upgrade it, and remove it.

This page covers the Helm chart. For defining systems and environments, see [getting-started.md](getting-started.md) and [concepts.md](concepts.md). For the dependency classes that give environments a database, see [dependencies.md](dependencies.md). For monitoring and troubleshooting after install, see [operations.md](operations.md). For every value and CRD field, see [reference.md](reference.md).

stackyard is alpha (v0.1). Its APIs (`stackyard.dev/v1alpha1`) may change incompatibly between releases. Read the [release notes](https://github.com/hotpathsystems/stackyard/releases) before you upgrade.

## Requirements

| Requirement | Notes |
|---|---|
| Kubernetes 1.32 or later | The chart declares `kubeVersion: ">=1.32.0-0"`. |
| Helm 3.8 or later | The chart is installed from an OCI registry. |
| Cluster-admin or equivalent rights | The chart installs CRDs, ClusterRoles, ClusterRoleBindings and ValidatingAdmissionPolicies. |
| CloudNativePG operator | Only if you use CloudNativePG-mode postgres. Direct-mode postgres and external dependencies do not need it. |
| Outbound access from the manager | To the GitHub API (`github.apiUrl`) and to the registries in `registry.allowedRegistries`. |

Release images are published for `linux/amd64` and `linux/arm64`.

## Install

Create the namespace and label it before you install. The label makes Kubernetes enforce the `restricted` Pod Security Standard, so the manager never runs unrestricted.

```sh
kubectl create namespace stackyard-system
kubectl label namespace stackyard-system pod-security.kubernetes.io/enforce=restricted

helm install stackyard oci://ghcr.io/hotpathsystems/charts/stackyard \
  --version 0.1.0 -n stackyard-system
```

Check that the manager is running:

```sh
kubectl -n stackyard-system rollout status deployment/stackyard-manager
```

Keep one stackyard release per cluster. The ClusterRoles, CRDs and policies have fixed names, so a second release would conflict with the first.

Before you install, verify the image and chart signatures (see [Verify signatures](#verify-signatures)).

## What the chart installs

| Object | Notes |
|---|---|
| CRDs `systems`, `environments`, `environmentrevisions`, `dependencyclasses`, `chartpolicies` (`stackyard.dev`) | Templates, so `helm upgrade` updates them. They carry `helm.sh/resource-policy: keep`, so `helm uninstall` leaves them and every object of those kinds. Set `crds.install: false` to manage them yourself. |
| Deployment `stackyard-manager` | The manager. `replicas` defaults to 2 (active/standby). |
| ServiceAccount `stackyard-manager` | Name set by `serviceAccount.name`. The admission policies match this name. |
| ClusterRole `stackyard-manager`, ClusterRoleBinding `stackyard-manager` | What the manager may do cluster-wide. It has no Secret access of its own. |
| Role and RoleBinding `stackyard-manager-leader-election` | Lets the manager use its one Lease, in the release namespace. |
| ClusterRoles `stackyard-env-apply`, `stackyard-env-sa`, `stackyard-env-rbac`, `stackyard-env-rbac-writer` | Templates the manager binds into each environment namespace. Bound only when needed (see [writing-charts.md](writing-charts.md) and [chart-policy.md](chart-policy.md)). |
| ClusterRole `stackyard-manager-chartpolicy` and its ClusterRoleBinding | Only with `policies.install: true`. Lets the manager bind ChartPolicy ceilings. |
| Five ValidatingAdmissionPolicies and their bindings | Only with `policies.install: true`: `stackyard-manager-scope`, `stackyard-manager-secrets`, `stackyard-manager-rbac`, `stackyard-apply-scope`, `stackyard-preview-ingress`. |
| ConfigMap `stackyard-preview` | Only with `policies.install: true`. Carries the preview settings to the Ingress policy. |
| Service `stackyard-manager-metrics` | Exposes the metrics port (see [Metrics and health](#metrics-and-health)). |
| PodDisruptionBudget `stackyard-manager` | Only when `replicas` is greater than 1. `minAvailable: 1`. |
| ClusterRole `stackyard-metrics-reader` | Only when `metrics.readerClusterRole` is true. It is not bound to anything. |
| `extraObjects` | Whatever you list there (see [Extra objects](#extra-objects)). |

## Configuration

Set values with `-f values.yaml` or `--set`. Unknown keys are rejected. The full list with defaults is in `deploy/helm/stackyard/values.yaml`. The tables below group the values by topic.

Keep your overrides in a values file and pass it on every upgrade:

```sh
helm upgrade stackyard oci://ghcr.io/hotpathsystems/charts/stackyard \
  --version 0.1.0 -n stackyard-system -f values.yaml
```

### Image

| Value | Default | Meaning |
|---|---|---|
| `image.repository` | `ghcr.io/hotpathsystems/stackyard` | Manager image. |
| `image.digest` | `""` | `sha256:<64 hex>`. Wins over `tag`. Released charts set it. |
| `image.tag` | `""` (becomes `v<appVersion>`) | Ignored when `image.digest` is set. |
| `image.pullPolicy` | `IfNotPresent` | |
| `imagePullSecrets` | `[]` | Pull secrets for the manager image. |

### GitHub

stackyard reads each chart from a GitHub repository, so the manager calls the GitHub API.

| Value | Default | Meaning |
|---|---|---|
| `github.app.id` | `0` | GitHub App ID. Set with `installationId` and `keySecret` to authenticate as an App. |
| `github.app.installationId` | `0` | The App's installation ID on the account that owns your chart repositories. |
| `github.app.keySecret` | `""` | Name of a Secret in the release namespace with a key `private-key` holding the App's PEM private key. |
| `github.tokenSecret` | `""` | Instead of an App: name of a Secret in the release namespace with a key `token`. Use a read-only token for the repositories that hold your charts. |
| `github.apiUrl` | `https://api.github.com` | API root. For GitHub Enterprise Server, use the API root of your instance, for example `https://ghe.example.com/api/v3`. |
| `github.allowInsecure` | `false` | Allows an `http://` API URL. For tests only. The token would travel in plain text. |

Without credentials, GitHub limits the manager to 60 requests per hour, which is too few for a busy cluster.

A GitHub App is the recommended credential. The manager mints its own installation tokens and renews each before it expires, so nothing needs rotating except the App key. Each token is limited to read-only Contents and Pull requests, even when the App holds more permissions. Create an App with read-only **Contents** and **Pull requests** permissions, install it on the repositories that hold your charts, and note the App ID and the installation ID (the number at the end of the installation's settings URL). Then:

```sh
kubectl -n stackyard-system create secret generic stackyard-github-app --from-file=private-key=<app>.private-key.pem

helm upgrade stackyard oci://ghcr.io/hotpathsystems/charts/stackyard \
  --version 0.1.0 -n stackyard-system --reuse-values \
  --set github.app.id=<app id> \
  --set github.app.installationId=<installation id> \
  --set github.app.keySecret=stackyard-github-app
```

To rotate the App key, update the Secret and restart the manager.

To use a personal or fine-grained access token instead:

```sh
kubectl -n stackyard-system create secret generic stackyard-github --from-literal=token=<token>

helm upgrade stackyard oci://ghcr.io/hotpathsystems/charts/stackyard \
  --version 0.1.0 -n stackyard-system --reuse-values \
  --set github.tokenSecret=stackyard-github
```

To rotate the token, update the Secret and restart the manager with `kubectl -n stackyard-system rollout restart deployment/stackyard-manager`.

### Registries

Image lookups go only to the hosts in `registry.allowedRegistries`.

| Value | Default | Meaning |
|---|---|---|
| `registry.allowedRegistries` | `ghcr.io`, `docker.io`, `index.docker.io`, `registry.k8s.io`, `quay.io`, `gcr.io` | Hostnames, with an optional port. No scheme or path. |
| `registry.authSecret` | `""` | Name of a Secret with a key `config.json` in Docker config format. Empty means anonymous access. |

Setting `allowedRegistries` replaces the whole list, so include the defaults you still need.

Only static `auths` entries in `config.json` are used. `credsStore` and `credHelpers` are ignored.

Registry hosts that resolve to private, loopback or link-local addresses are refused, which stops image lookups from reaching internal services. If your images live in a registry on a private address, add its host to `allowedRegistries`; an explicitly allowlisted host is exempt from the private-range check. Loopback, link-local and multicast addresses are always refused.

### Image tags

| Value | Default | Meaning |
|---|---|---|
| `imageTagTemplate` | `""` (built-in `sha-{{.Commit}}`) | Go template over `.Commit` (40 hex characters) and `.ShortCommit` (7 characters). The result must be a valid image tag. It is checked at startup. |

The template decides which tag the manager looks up for a commit when an Environment does not pin an `imageDigest`. Pinning `imageDigest` skips the digest lookup.

### Capacity

| Value | Default | Meaning |
|---|---|---|
| `maxEnvironments` | `400` | Environments across all namespaces. Environments beyond the cap report `CapacityExceeded` and are admitted oldest first as room frees up. |
| `maxConcurrentReconciles` | `4` | Reconciles that run at once. |
| `envQuota.pods` | `"50"` | ResourceQuota `pods` in every environment namespace. |
| `envQuota.requestsCpu` | `"8"` | ResourceQuota `requests.cpu`. |
| `envQuota.requestsMemory` | `16Gi` | ResourceQuota `requests.memory`. |
| `envQuota.secrets` | `"100"` | ResourceQuota `secrets`. |
| `envQuota.ingresses` | `"5"` | ResourceQuota `count/ingresses.networking.k8s.io`. |

A DependencyClass can set its own `maxEnvironments` on top of the cluster-wide cap (see [dependencies.md](dependencies.md)).

The other quota and LimitRange values are fixed. See [writing-charts](writing-charts.md#resources-quota-and-limits).

### Timeouts

| Value | Default | Meaning |
|---|---|---|
| `resolutionTimeout` | `15m` | After this long in `ImageNotFound`, the reason changes to `ResolutionTimedOut`. The manager keeps polling, every 5 minutes. |
| `dependencyTimeout` | `5m` | How long CloudNativePG resources may take to be applied (then `DependencyFailed`), and how long teardown may wait on a dependency (then `DependencyStuck`). |

Values are Go durations, such as `90s` or `15m`.

### High availability

| Value | Default | Meaning |
|---|---|---|
| `replicas` | `2` | Active/standby. Only the leader reconciles. More replicas add no capacity. |
| `leaderElection.enabled` | `true` | Required when `replicas` is greater than 1. The chart fails otherwise. |
| `topologySpread` | `true` | Spreads replicas across nodes and zones where the scheduler can. This is a soft preference: replicas still share a node rather than wait. |

With more than one replica, a PodDisruptionBudget keeps one replica running through node drains. A standby takes over within about 15 seconds if the leader dies. See [operations.md](operations.md#ha-and-leader-election) for details.

### Metrics and health

| Value | Default | Meaning |
|---|---|---|
| `metrics.port` | `8443` | HTTPS port for `/metrics`. It is authenticated with TokenReview and SubjectAccessReview. |
| `metrics.readerClusterRole` | `true` | Installs the ClusterRole `stackyard-metrics-reader`, which grants `get` on `/metrics`. The chart binds it to nothing. |
| `health.port` | `8081` | Serves `/healthz` (liveness) and `/readyz` (readiness). |

To let a scraper read the metrics, bind the reader role to its ServiceAccount. For example, for a Prometheus ServiceAccount `prometheus` in namespace `monitoring`:

```sh
kubectl create clusterrolebinding stackyard-metrics-scraper \
  --clusterrole=stackyard-metrics-reader \
  --serviceaccount=monitoring:prometheus
```

The metrics Service is `stackyard-manager-metrics` in the release namespace, on the port named `metrics`. The full list of metrics is in [operations.md](operations.md#metrics).

### Preview URLs

Preview hosts are off by default. Turning them on needs `preview.domain`, `preview.ingressClass`, `preview.controllerNamespace` and `preview.controllerPodLabels`, plus optional annotations, subdomains and prefixes. See [preview-ingress.md](preview-ingress.md) for the settings, how the Ingress is fenced, and what the controller must be able to reach.

### Admission policies

| Value | Default | Meaning |
|---|---|---|
| `policies.install` | `true` | Installs the five ValidatingAdmissionPolicies, the preview ConfigMap, and the ClusterRole and binding that let ChartPolicy work. |

Leave this `true`. With `false`, the manager is no longer confined to `sy-*` namespaces it owns, and ChartPolicy grants do not work. The chart prints a warning. If you disable the policies, read [security.md](security.md) first and enforce an equivalent boundary yourself.

### Manager resources and scheduling

| Value | Default | Meaning |
|---|---|---|
| `resources.requests` | `cpu: 50m`, `memory: 64Mi` | |
| `resources.limits.memory` | `256Mi` | |
| `goMemLimit` | `230MiB` | Sets `GOMEMLIMIT`. Keep it about 10% under the memory limit, or leave it empty to unset it. |
| `podAnnotations`, `nodeSelector`, `tolerations`, `affinity` | empty | Standard scheduling and pod metadata. |

### CRDs

| Value | Default | Meaning |
|---|---|---|
| `crds.install` | `true` | Installs the CRDs with the release. Set `false` to install them yourself. The CRD manifests are in `config/crd/bases/` in the repository. |

### Extra arguments

`extraArgs` is appended to the manager's command line. An entry that contains `allow-insecure-github` fails the install; use `github.allowInsecure` for that. Prefer the dedicated values above over `extraArgs` wherever one exists.

### Extra objects

`extraObjects` installs additional manifests with the release, one per list entry. A map entry is rendered with `toYaml` and then templates; a string entry is rendered as a template. Templates such as `{{ .Release.Namespace }}` work in both.

```yaml
extraObjects:
  - apiVersion: v1
    kind: ConfigMap
    metadata:
      name: example
      namespace: "{{ .Release.Namespace }}"
```

These objects are installed with the permissions of whoever runs `helm`. They are not environment chart content, so they do not pass through the render rules or ChartPolicy. Use them for cluster-level objects you manage, not for anything an application team should be able to change.

## Dependency access

The chart grants the manager no access to any database or to any Secret that holds database credentials. Each DependencyClass needs an admin to grant the manager a Role in the namespace that holds its target. Without this grant, the dependency reports `DependencyFailed` or `OperatorMissing`.

Copy and edit the examples in `config/rbac/examples/`:

- `cnpg-cluster-namespace.yaml` for a CloudNativePG cluster.
- `direct-connection.yaml` for a PostgreSQL instance reached with an admin connection Secret.
- `external-secret.yaml` for an external Secret.

Each example binds a Role to the ServiceAccount `stackyard-manager` in `stackyard-system`. If you changed `serviceAccount.name` or the release namespace, change the subject to match. The per-provider setup is in [dependencies.md](dependencies.md).

## Verify signatures

Release images and charts are signed keylessly with cosign. The release notes list the image digest and the chart digest. Verify both before you install.

```sh
cosign verify \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github.com/hotpathsystems/stackyard/\.github/workflows/release\.yml@refs/heads/main$' \
  ghcr.io/hotpathsystems/stackyard@<image-digest>

cosign verify \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github.com/hotpathsystems/stackyard/\.github/workflows/release\.yml@refs/heads/main$' \
  ghcr.io/hotpathsystems/charts/stackyard@<chart-digest>
```

Replace `<image-digest>` and `<chart-digest>` with the `sha256:` values from the release notes.

### Image tags

| Tag | Points at |
|---|---|
| `vX.Y.Z` | That release. Never moves. |
| `latest` | The newest stable release (not a `-pre`). |
| `main` | The newest commit on `main`. Unreleased; for trying a fix before it ships. |
| `sha-<commit>` | That commit on `main` (40 hex characters). Never moves. |

`main` and `sha-<commit>` images are signed by `ci.yml`, not `release.yml`, so the commands above reject them. To verify one, use the identity `'^https://github.com/hotpathsystems/stackyard/\.github/workflows/ci\.yml@refs/heads/main$'`. The chart is published by releases only; to run a `main` image, override `image.digest` on a released chart with that image's digest (a released chart sets one, and it wins over `image.tag`).

## Upgrade

```sh
helm upgrade stackyard oci://ghcr.io/hotpathsystems/charts/stackyard \
  --version <new-version> -n stackyard-system -f values.yaml
```

Before you upgrade:

- Read the [release notes](https://github.com/hotpathsystems/stackyard/releases) for the new version. While stackyard is alpha, an upgrade may make incompatible API changes. Some objects may then need to be deleted and recreated. The release notes say so when that applies.
- Check your values file against the new `values.yaml`. New versions can change defaults. Pass your overrides with `-f` rather than relying on `--reuse-values`.

The CRDs are chart templates, so `helm upgrade` applies their new schema. Environments keep running while the manager is replaced: the standby takes over the leader role during the rollout.

## Uninstall

Environments are torn down by the manager. Their namespaces, and the database objects they hold, are removed only while the manager runs. Remove them first.

1. Delete every Environment while the manager is still running. You can delete them individually, or delete each namespace's Environments with `kubectl -n <namespace> delete environments --all`.
2. Wait until `kubectl get environments --all-namespaces` shows none.
3. Uninstall the release:

   ```sh
   helm uninstall stackyard -n stackyard-system
   ```

4. Delete the CRDs, only if you want them gone too:

   ```sh
   kubectl delete crd systems.stackyard.dev environments.stackyard.dev \
     environmentrevisions.stackyard.dev dependencyclasses.stackyard.dev \
     chartpolicies.stackyard.dev
   ```

After `helm uninstall`, the CRDs remain, and so does every object of those kinds (Systems, DependencyClasses, ChartPolicies, and any Environments or EnvironmentRevisions you did not delete). Helm removes the manager, its RBAC, the policies, the Service and the PodDisruptionBudget.

If you uninstall before deleting the Environments, they stay in place with their `stackyard.dev/teardown` finalizer and cannot finish deleting until the manager is back. Reinstall the same version to resume teardown, then follow the steps above. To keep an Environment's objects when you delete it, see [dependencies.md](dependencies.md#teardown-and-orphan-on-delete).
