# Reference

**Audience:** anyone who needs an exact field, annotation, flag, value, or limit. This is a lookup page. For how the pieces fit together, start with [concepts](concepts.md).

stackyard's API group is `stackyard.dev/v1alpha1`. The API is alpha: fields and behaviour can change incompatibly before v1beta1, and there are no conversion webhooks yet.

The CRDs carry field descriptions, so you can also read them from the cluster:

```sh
kubectl explain environment.spec --recursive
kubectl explain system.spec.components
```

## Custom resources

| Kind | Scope | Short names | Printer columns |
| --- | --- | --- | --- |
| `System` | Namespaced | none | Age |
| `Environment` | Namespaced | none | System, Ready, Namespace, Host, Expires, Age |
| `EnvironmentRevision` | Namespaced | none | Environment, Hash, Age |
| `DependencyClass` | Cluster | none | Type, Age |
| `ChartPolicy` | Cluster | none | Namespaces, Kinds, Custom (`-o wide` only), Ceiling, Age |

Only `Environment` has a status subresource. `EnvironmentRevision` objects are created by the controller and their `spec` is immutable.

### System

`System` declares the components (one chart in one repo each) and the dependencies of a multi-repo application. A `System` must live in the same namespace as the `Environment`s that use it.

| Field path | Type | Required | Default | Validation | Description |
| --- | --- | --- | --- | --- | --- |
| `spec.components` | list of component, keyed by `name` | no | none | max 32 | Helm charts in git repos, one per component. |
| `spec.components[].name` | string | yes | none | 1-63 chars, `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$` | Identifies the component in `Environment` overrides and `needs` lists. |
| `spec.components[].repo` | string | yes | none | 1-200 chars, `owner/name`; neither part may be `.` or `..` | GitHub repository holding the chart. |
| `spec.components[].chartPath` | string | yes | none | 1-200 chars, relative, no `..` | Directory of the chart inside the repo. |
| `spec.components[].image` | string | yes | none | 1-300 chars; repository only, no tag or digest | Image the chart runs. stackyard resolves its digest per commit. |
| `spec.components[].extraImages` | list of strings | no | none | repositories only, no tag or digest | Other repositories the chart runs, such as an init container's. stackyard resolves each digest per commit and pins containers that use them. |
| `spec.components[].defaultRef` | string | yes | none | 1-200 chars | Branch or tag used when an `Environment` does not pin the component. |
| `spec.components[].needs` | set of strings | no | none | max 16; each at most 63 chars | Names of `spec.dependencies` entries this component needs. |
| `spec.components[].chart.url` | string | with `chart` | none | max 500 chars, `https://`; must match a `--chart-url-prefix` | A packaged chart (`.tgz`) to render instead of the chart at `chartPath`. `chartPath` then holds only the files below. stackyard pins the archive's sha256 per revision. |
| `spec.components[].chart.valuesFiles` | list of strings | no | none | max 8; relative, no `..` | Files under `chartPath`, merged in order over the archive's values like repeated `helm -f`. |
| `spec.components[].chart.templateFiles` | list of strings | no | none | max 16; relative, no `..`; `path.Match` patterns | Files under `chartPath` added to the archive's `templates/`. A pattern that matches nothing fails the render. |
| `spec.components[].values` | object | no | none | any YAML object | Merged over the chart's values, after `chart.valuesFiles`. In the values' text (use them inside string values), `${stackyard.namespace}`, `${stackyard.environment}`, `${stackyard.commit}` and `${stackyard.host}` (the preview host) are replaced. `${stackyard.host}` is an error when preview Ingress is off, and so is any other unknown `${stackyard.*}` placeholder. The `stackyard` key is always stackyard's own. |
| `spec.dependencies` | list of dependency, keyed by `name` | no | none | max 16 | Dependencies an `Environment` can bind. |
| `spec.dependencies[].name` | string | yes | none | 1-63 chars, DNS label | Dependency name. |
| `spec.dependencies[].type` | enum | yes | none | `postgres` or `external` | Kind of dependency. |
| `spec.dependencies[].defaultClass` | string | yes | none | 1-253 chars; must be in `allowedClasses` | `DependencyClass` used when the `Environment` does not choose one. |
| `spec.dependencies[].allowedClasses` | set of strings | yes | none | 1-16 items; each at most 253 chars | `DependencyClass` names an `Environment` may choose. |

CEL rule on the `System` spec: every entry in a component's `needs` must name an entry in `spec.dependencies`.

### Environment

`Environment` is one isolated instance of a `System`. A preview is an `Environment` created by CI (see [ci](ci.md)).

| Field path | Type | Required | Default | Validation | Description |
| --- | --- | --- | --- | --- | --- |
| `spec.systemName` | string | yes | none | min 1 char; immutable | `System` in the same namespace. |
| `spec.trust` | enum | no | `Trusted` | `Trusted` only in v0.1; immutable | The API rejects any other value in v0.1. |
| `spec.ttl` | duration | no | unset (never expires) | greater than 0 and at most `720h` | How long the Environment lives. The clock starts at the first reconcile and restarts when `ttl` or the `stackyard.dev/extend` annotation changes. See [Annotations](#annotations-you-set). |
| `spec.components` | map of component override, keyed by component name | no | none | max 32 entries; keys are DNS labels | Overrides the `System` default for a component. |
| `spec.components.<name>.commit` | string | no | none | 40 lowercase hex characters | Pins the chart to this commit. |
| `spec.components.<name>.ref` | string | no | none | 1-200 chars | Branch or tag, resolved to a commit when the Environment is reconciled. |
| `spec.components.<name>.pullRequest` | integer (int32) | no | none | min 1 | Pins the head commit of this pull request. The head must be in the base repository. |
| `spec.components.<name>.imageDigest` | string | no | none | `sha256:` followed by 64 lowercase hex characters | Overrides the digest otherwise resolved from the image tag. Can accompany any pin, or none. |
| `spec.dependencies` | map of dependency binding, keyed by dependency name | no | none | max 16 entries; keys are DNS labels | Chooses a `DependencyClass` per dependency. |
| `spec.dependencies.<name>.className` | string | yes | none | 1-253 chars | Name of a cluster-scoped `DependencyClass`. |

CEL rule: at most one of `commit`, `ref` and `pullRequest` may be set on a component.

Status fields:

| Field path | Type | Description |
| --- | --- | --- |
| `status.observedGeneration` | integer | `metadata.generation` the status was computed from. |
| `status.conditions` | list of conditions, keyed by `type` | `Resolved`, `DependenciesReady`, `Deployed`, `Ready`, `Expired`, and `Deprovisioned` on deleting Environments. See [operations](operations.md#conditions). |
| `status.knownOverrides` | set of strings, max 48 | Keys (`components/<name>`, `dependencies/<name>`) present at the last successful resolve. A listed key that the `System` no longer defines is ignored. An unlisted unknown key fails with `UnknownOverride`. |
| `status.namespace` | string | The workload namespace (`sy-<8hex>-<name>`). |
| `status.host` | string | The preview host. Set only when an Ingress is in the inventory. Empty when previews are off. |
| `status.appliedPreview` | string | Fingerprint of the preview Ingress settings used by the last successful apply. Empty when previews were off. |
| `status.appliedPolicy` | string | Fingerprint of the `ChartPolicy` custom kinds used by the last successful apply. Empty when there were none. |
| `status.desiredRevision` | string | Name of the `EnvironmentRevision` the controller wants applied. |
| `status.appliedRevision` | string | Name of the `EnvironmentRevision` last applied. |
| `status.ttlAnchorTime` | time | When the TTL clock started. |
| `status.expiryTime` | time | `ttlAnchorTime` plus `spec.ttl`. |
| `status.observedTTL` | duration | The `spec.ttl` value `ttlAnchorTime` was set for. |
| `status.observedExtend` | string | The `stackyard.dev/extend` value `ttlAnchorTime` was set for. |
| `status.lastWarningThreshold` | duration | The smallest TTL warning threshold (`24h` or `1h`) an `ExpiringSoon` event was already sent for. |
| `status.inventory` | list, max 1000 | Objects applied to the cluster, each with `group` (optional), `version`, `kind` and `name`. Used for pruning and teardown. |
| `status.dependencies` | list, keyed by `name`, max 64 | Dependencies stackyard has started provisioning, with the class name and a snapshot of that class. Written before the provider is first called, so teardown deprovisions exactly these. `scopedNames` is true when the provider names what it creates from the environment and the dependency name; it is unset on records written by earlier releases, which keep their names (see [dependencies](dependencies.md#naming-and-upgrades)). |

### EnvironmentRevision

The controller creates one `EnvironmentRevision` per distinct resolved state. It holds commits and image digests only, never branches or tags. Its name is `<environment>-<hash[:10]>`. Each `Environment` keeps the five most recent revisions, always including the applied and desired ones. Its `spec` is immutable.

| Field path | Type | Description |
| --- | --- | --- |
| `spec.environmentName` | string | The `Environment` this revision belongs to. |
| `spec.trust` | enum | Copied from the `Environment`. |
| `spec.hash` | string | sha256 of the spec, 64 lowercase hex characters. The encoding is stable but is not a formal canonical form. |
| `spec.components[].name` | string | Component name. |
| `spec.components[].chartSource.repo` | string | `owner/name`. |
| `spec.components[].chartSource.commit` | string | 40 lowercase hex characters. |
| `spec.components[].chartSource.path` | string | Chart directory in the repo. |
| `spec.components[].image.repository` | string | Image repository without tag or digest. |
| `spec.components[].image.digest` | string | `sha256:` digest of the image. |
| `spec.dependencies[].name` | string | Dependency name. |
| `spec.dependencies[].className` | string | `DependencyClass` used. |
| `spec.dependencies[].bindingSecretName` | string | Name of the binding Secret in the workload namespace (`<dependency>-binding`). |

The controller sets the annotation `stackyard.dev/sequence` on each revision.

### DependencyClass

`DependencyClass` is an admin-owned recipe for satisfying a dependency. The class name is what an `Environment` references in `spec.dependencies.<name>.className`.

CEL rule: exactly one of `postgres` or `external` must be set, and it must match `type`.

| Field path | Type | Required | Default | Validation | Description |
| --- | --- | --- | --- | --- | --- |
| `spec.type` | enum | yes | none | `postgres` or `external` | Kind of dependency. |
| `spec.maxEnvironments` | integer (int32) | no | unlimited (apart from the cluster-wide limit) | min 1 | Caps the number of Environments that may use this class. |
| `spec.postgres.clusterName` | string | with `clusterNamespace` | none | min 1 char | CloudNativePG mode: the `Cluster` name. Set both, and only when `connection` is unset. |
| `spec.postgres.clusterNamespace` | string | with `clusterName` | none | min 1 char | CloudNativePG mode: the `Cluster` namespace. |
| `spec.postgres.connection.secretName` | string | yes, in direct mode | none | min 1 char | Direct mode: Secret holding the admin connection. |
| `spec.postgres.connection.secretNamespace` | string | yes, in direct mode | none | min 1 char | Direct mode: namespace of that Secret. |
| `spec.postgres.egress` | list, max 16 | direct mode only, and then required | none | see [egress entries](#egress-entries) | Destinations environment pods may reach. Only valid with `connection`. |
| `spec.postgres.template` | string | no | none | | Admin-provided template database to copy. |
| `spec.postgres.connectionLimit` | integer | no | `10` | min 1 | Connection limit of the role created per postgres dependency of an Environment. Counts against the cluster's connection budget. |
| `spec.postgres.statementTimeout` | duration | no | none | at least `1ms` | Role-level `statement_timeout`. |
| `spec.postgres.lockTimeout` | duration | no | none | at least `1ms` | Role-level `lock_timeout`. |
| `spec.postgres.idleInTransactionSessionTimeout` | duration | no | none | at least `1ms` | Role-level `idle_in_transaction_session_timeout`. |
| `spec.postgres.poolerServiceName` | string | no | none | CloudNativePG mode only | Adds a `pooler-uri` key to the binding Secret. |
| `spec.postgres.reserveConnections` | integer | no | `10` | min 0 | Admission headroom on the cluster, on top of PostgreSQL's own reserved connections. Must cover connections made outside stackyard's roles (operator, replication, poolers, monitoring). |
| `spec.external.secretName` | string | yes, for `external` | none | min 1 char | Secret whose keys are copied into the binding Secret. |
| `spec.external.secretNamespace` | string | yes, for `external` | none | min 1 char | Namespace of that Secret. |
| `spec.external.egress` | list, max 16 | no | none | see [egress entries](#egress-entries) | Destinations environment pods may reach. |

CEL rules on the postgres block:

- Exactly one of `connection` or `clusterName`+`clusterNamespace` must be set.
- `clusterName` and `clusterNamespace` must be set together.
- `connection` requires a non-empty `egress`.
- `connection` does not support `poolerServiceName`.
- `egress` is only valid with `connection`.

#### Egress entries

| Field | Type | Validation |
| --- | --- | --- |
| `cidr` | string | Must be a CIDR, not `/0`. Must not overlap `169.254.0.0/16`, `fe80::/10`, `127.0.0.0/8` or `::/80`. Max 64 chars. |
| `ports` | set of integers | 1 to 16 entries, each 1-65535. TCP only. |

### ChartPolicy

`ChartPolicy` is an admin-owned grant. It lets the charts of selected Systems render RBAC objects (within a ceiling) and namespaced custom resources (within CEL fences). For the full model, see [chart-policy](chart-policy.md).

CEL rules on the spec:

- At least one of `allowKinds` or `customKinds` is required.
- `ceilingClusterRole` is required when any kind other than `ServiceAccount` is allowed, or when `customKinds` is set.
- `ceilingClusterRole` must not be set when only `ServiceAccount` is allowed.

| Field path | Type | Required | Default | Validation | Description |
| --- | --- | --- | --- | --- | --- |
| `spec.selector.namespaces` | set of strings | yes | none | 1-64 items; each 1-253 chars | `System` namespaces the policy applies to. |
| `spec.selector.systems` | set of strings | no | all Systems in those namespaces | max 64; each 1-253 chars | Narrows the policy to Systems with these names. |
| `spec.allowKinds` | set of enums | no | none | 1-5 items; `ServiceAccount`, `Role`, `RoleBinding`, `ClusterRole`, `ClusterRoleBinding` | Built-in RBAC kinds the charts may render. |
| `spec.customKinds` | list, keyed by `kind` | no | none | 1-16 items | Namespaced custom resources the charts may render. |
| `spec.customKinds[].kind` | string | yes | none | `<group>/<version>/<Kind>`, max 317 chars | Custom resource kind. Built-in groups (`*.k8s.io` other than `*.x-k8s.io`, and `*.kubernetes.io`) and `stackyard.dev` are refused. |
| `spec.customKinds[].rules` | list of rules | yes | none | 1-16 items | Every rule must be true for every rendered object of this kind. |
| `spec.customKinds[].rules[].expression` | string | yes | none | 1-4096 chars; CEL | Evaluated over the variables listed below. An error fails the rule. |
| `spec.customKinds[].rules[].message` | string | yes | none | 1-256 chars | Shown to the chart's owners when the rule fails. |
| `spec.customKinds[].ready` | string | no | empty | max 4096 chars; CEL over `object` | Readiness of the live object. Empty means ready when there is no `Ready` condition or it is `True`. An error means not ready. |
| `spec.ceilingClusterRole` | string | with RBAC kinds or `customKinds` | none | 19-253 chars, starts with `stackyard-ceiling-` | The most any environment of the selected Systems may grant. |
| `spec.bindableClusterRoles` | set of strings | no | none | max 16; DNS subdomain names; not `stackyard-*`, `system:*`, `*-ceiling`, `*-rbac-writer`, `cluster-admin`, `admin` or `edit` | Existing ClusterRoles a chart RoleBinding may reference. The ceiling must cover their rules. |
| `spec.podSecurity` | enum | no | `restricted` | `restricted` or `baseline` | Pod Security Standard enforced on the environment namespaces. `baseline` on any matching policy wins. |

CEL variables available to `rules[].expression`:

| Variable | Meaning |
| --- | --- |
| `object` | The rendered object, with `metadata.namespace` already set to the environment namespace. |
| `environment` | The Environment's name. |
| `system` | `<namespace>/<name>` of the System. |
| `previewHost` | The preview host, or empty. |
| `previewDomain` | The preview domain, or `""` when preview Ingress is off. |

`ready` sees only `object`. The cost limit for CEL is 1,000,000. The `strings` extension is available.

Ceiling ClusterRole requirements (otherwise the System gets `Resolved=False/PolicyCeilingInvalid`):

- The name starts with `stackyard-ceiling-`.
- It has the label `stackyard.dev/ceiling: "true"`.
- It has no `aggregationRule`.
- No `*` in `apiGroups`, `resources` or `verbs`.
- No `escalate`, `bind` or `impersonate` verbs.
- No `nonResourceURLs`.

## Conditions and reasons

The full table of condition types, reasons and the action for each is in [operations](operations.md#conditions). Reason constants are defined in `api/v1alpha1/groupversion_info.go` and `internal/controller/reasons.go`.

## Annotations

### Annotations you set

Set these on an `Environment`:

| Annotation | Value | Effect |
| --- | --- | --- |
| `stackyard.dev/extend` | any string | Changing the value restarts the TTL clock. CI sets it to the commit SHA so every push extends the preview. |
| `stackyard.dev/pinned` | `"true"` | Keeps an expired `Environment` instead of deleting it. |
| `stackyard.dev/orphan-on-delete` | `"true"` | Teardown leaves the namespace, cluster RBAC, inventory and dependency objects in place. |

### Annotations stackyard writes

| Object | Annotation | Meaning |
| --- | --- | --- |
| `EnvironmentRevision` | `stackyard.dev/sequence` | Sequence number of the revision. |
| Binding Secret | `stackyard.dev/source-hash` | Hash of the Secret's source. Changes on rotation. Pods are not restarted when it changes. |

## Labels and finalizer

| Label or field | Set on | Value |
| --- | --- | --- |
| `stackyard.dev/environment-uid` | the workload namespace and every object stackyard applies | the `Environment`'s UID |
| `stackyard.dev/environment` | the workload namespace | the `Environment`'s namespace and name, `<namespace>.<name>` |
| `stackyard.dev/preview-label` | the workload namespace | 16 hex characters, the preview label |
| `pod-security.kubernetes.io/enforce` | the workload namespace | `restricted` |
| `app.kubernetes.io/managed-by` | stackyard-owned objects | `stackyard` |
| `stackyard.dev/ceiling` | ceiling ClusterRoles (you set it) | `"true"`, required |

- Finalizer: `stackyard.dev/teardown` on each `Environment`. Teardown removes it when it finishes, including when `orphan-on-delete` skips deleting objects.
- Server-side apply field owner: `stackyard`.

The workload namespace is named `sy-<8hex>-<environment name>`, truncated to 63 characters. It holds a ServiceAccount and RoleBinding named `stackyard-apply`, default-deny NetworkPolicies, a ResourceQuota `stackyard-quota` and a LimitRange `stackyard-defaults`. Charts may not render RoleBindings named `stackyard-apply`, `stackyard-sa`, `stackyard-rbac`, or `stackyard-ceiling`, or ClusterRoleBindings named `<namespace>-ceiling` or `<namespace>-rbac-writer`.

## Manager flags and the chart values that set them

The manager logs JSON to stderr, uses leader election, serves `/healthz` and `/readyz`, and serves metrics over TLS with authentication and authorization. The pod runs as UID 65532 with a read-only root filesystem and all capabilities dropped.

You normally set these through Helm values, not flags. The chart's `extraArgs` value appends raw flags, but see the note below the table. Set the `--preview-*` flags through the `preview.*` values, not `extraArgs`: the chart renders the admission policy's ConfigMap from `preview.*`, so a flag set only in `extraArgs` makes the manager and the policy disagree.

| Flag | Default in the binary | Chart value | Chart default |
| --- | --- | --- | --- |
| `--metrics-bind-address` | `:8443` | `metrics.port` | `8443` |
| `--health-probe-bind-address` | `:8081` | `health.port` | `8081` |
| `--leader-elect` | `false` | `leaderElection.enabled` | `true` |
| `--max-concurrent-reconciles` | `4` | `maxConcurrentReconciles` | `4` |
| `--max-environments` | `400` | `maxEnvironments` | `400` |
| `--github-api-url` | `https://api.github.com` | `github.apiUrl` | `https://api.github.com` |
| `--allow-insecure-github` | `false` | `github.allowInsecure` | `false` |
| `--github-token-file` | empty | `github.tokenSecret` | `""` (unauthenticated, 60 requests per hour) |
| `--github-app-id` | `0` | `github.app.id` | `0` (no App) |
| `--github-app-installation-id` | `0` | `github.app.installationId` | `0` |
| `--github-app-key-file` | empty | `github.app.keySecret` | `""` |
| `--chart-url-prefix` | empty | `chartUrlPrefixes` | `[]` (external charts refused) |
| `--registry-auth-file` | empty | `registry.authSecret` | `""` (anonymous) |
| `--allowed-registries` | `ghcr.io,docker.io,index.docker.io,registry.k8s.io,quay.io,gcr.io` | `registry.allowedRegistries` | the same six hosts |
| `--image-tag-template` | `sha-{{.Commit}}` | `imageTagTemplate` | `""` (use the binary default) |
| `--resolution-timeout` | `15m` | `resolutionTimeout` | `15m` |
| `--dependency-timeout` | `5m` | `dependencyTimeout` | `5m` |
| `--env-quota-pods` | `50` | `envQuota.pods` | `"50"` |
| `--env-quota-requests-cpu` | `8` | `envQuota.requestsCpu` | `"8"` |
| `--env-quota-requests-memory` | `16Gi` | `envQuota.requestsMemory` | `16Gi` |
| `--env-quota-secrets` | `100` | `envQuota.secrets` | `"100"` |
| `--env-quota-ingresses` | `5` | `envQuota.ingresses` | `"5"` |
| `--preview-domain` | empty (previews off) | `preview.domain` | `""` |
| `--preview-ingress-class` | empty | `preview.ingressClass` | `""` |
| `--preview-ingress-annotations` | empty | `preview.ingressAnnotations` | `[]` |
| `--preview-ingress-annotation-values` | empty | `preview.ingressAnnotationValues` | `{}` |
| `--preview-controller-namespace` | empty | `preview.controllerNamespace` | `""` |
| `--preview-controller-pod-labels` | empty | `preview.controllerPodLabels` | `{}` |
| `--preview-subdomains` | `false` | `preview.subdomains` | `false` |
| `--preview-prefixes` | `false` | `preview.prefixes` | `false` |

Notes:

- When `preview.domain` is set, `ingressClass`, `controllerNamespace` and at least one `controllerPodLabels` entry are required.
- The chart fails if `replicas` is greater than 1 and `leaderElection.enabled` is false.
- The chart fails if `extraArgs` contains `allow-insecure-github`. Use `github.allowInsecure` instead.
- `--preview-ingress-annotations` refuses keys that contain `snippet`, `kubernetes.io/ingress.class`, Traefik router keys, `mirror*`, `server-alias`, `auth-url`, `auth-tls-secret`, `proxy-ssl-secret` and `use-regex`.
- `--preview-ingress-annotation-values` takes newline-separated `key=value` lines, one per allowed value, and is not subject to the refused-key list above.
- `--dependency-timeout` covers the CloudNativePG apply wait and the teardown wait.
- The chart sets `GOMEMLIMIT` from `goMemLimit`.

## Helm values

Source: `deploy/helm/stackyard/values.yaml`. Unknown keys are rejected by `values.schema.json`. Install with the command in [install](install.md).

| Key | Default | Meaning |
| --- | --- | --- |
| `image.repository` | `ghcr.io/hotpathsystems/stackyard` | Manager image repository. |
| `image.tag` | `""` (uses `v<appVersion>`) | Image tag. Ignored when `image.digest` is set. |
| `image.digest` | `""` | Image digest, `sha256:<64 hex>`. Wins over the tag. Release charts set it. |
| `image.pullPolicy` | `IfNotPresent` | Pull policy for the manager image. |
| `imagePullSecrets` | `[]` | Pull secrets for the manager image. |
| `replicas` | `2` | Active/standby. Only the leader reconciles. Above 1, a PodDisruptionBudget with `minAvailable: 1` is created. |
| `topologySpread` | `true` | Soft spread across hostname and zone. |
| `serviceAccount.name` | `stackyard-manager` | Manager ServiceAccount name. The admission policies match the manager by this name in any namespace. |
| `crds.install` | `true` | Install the CRDs. They are kept on uninstall. |
| `policies.install` | `true` | Install the five ValidatingAdmissionPolicies, their bindings, the `stackyard-preview` ConfigMap, and the ChartPolicy ClusterRole. `false` removes the confinement and all ChartPolicy grants. |
| `preview.domain` | `""` | Wildcard DNS domain for preview hosts. Empty turns previews off. |
| `preview.ingressClass` | `""` | IngressClass preview Ingresses must use. |
| `preview.ingressAnnotations` | `[]` | Annotation keys preview Ingresses may set. |
| `preview.ingressAnnotationValues` | `{}` | Map of annotation key to a list of exact values an Ingress may carry for it. A key may be one `ingressAnnotations` refuses, but it must still be a valid annotation key. Each list needs at least one value, and values may not start or end with whitespace; the chart rejects bad keys, empty lists and padded values at render time. Needs `preview.domain`. See [preview Ingress](preview-ingress.md#pinned-annotation-values). |
| `preview.controllerNamespace` | `""` | Namespace of the ingress controller, allowed to reach environment pods. |
| `preview.controllerPodLabels` | `{}` | Labels selecting the ingress controller pods. |
| `preview.subdomains` | `false` | Also allow one DNS label in front of the preview host. Needs `preview.domain`. |
| `preview.prefixes` | `false` | Also allow `<prefix>-<preview label>.<domain>` hosts, covered by a `*.<domain>` wildcard certificate. Needs `preview.domain`. |
| `github.apiUrl` | `https://api.github.com` | GitHub API base URL. |
| `github.allowInsecure` | `false` | Allow a non-https GitHub URL. For tests only. |
| `github.tokenSecret` | `""` | Existing Secret in the release namespace with key `token`. Read-only access to the chart repos. |
| `github.app.id`, `github.app.installationId` | `0` | Authenticate as this GitHub App installation (not with `tokenSecret`). |
| `github.app.keySecret` | `""` | Existing Secret in the release namespace with key `private-key`: the App's PEM key. |
| `chartUrlPrefixes` | `[]` | https URL prefixes a component's `chart.url` may start with, such as a Helm repository's `charts/` path. Matched on host and whole path segments. Empty refuses external charts. |
| `registry.allowedRegistries` | six defaults (see flags table) | Hosts images may be looked up on, as `hostname[:port]`. |
| `registry.authSecret` | `""` | Existing Secret with key `config.json` (Docker config JSON). Only static `auths` are used. For `*.pkg.dev` and `gcr.io`, the manager falls back to the pod's Google credentials (Workload Identity), so no key file is needed. Other hosts stay anonymous. A System can then resolve any image those credentials can read, so grant the manager's Google identity read on the repositories your Systems use, not project-wide. |
| `imageTagTemplate` | `""` | Go template over `.Commit` and `.ShortCommit` that gives the image tag for a commit. Empty uses `sha-{{.Commit}}`. |
| `resolutionTimeout` | `15m` | Go duration. How long an image may be missing before `ResolutionTimedOut`. |
| `dependencyTimeout` | `5m` | Go duration. How long CloudNativePG resources may take to be applied (`DependencyFailed`), and how long teardown may wait (`DependencyStuck`). |
| `maxConcurrentReconciles` | `4` | Concurrent Environment reconciles. |
| `maxEnvironments` | `400` | Environments across all namespaces. |
| `envQuota.pods` | `"50"` | ResourceQuota `pods` in each environment namespace. |
| `envQuota.requestsCpu` | `"8"` | ResourceQuota `requests.cpu`. |
| `envQuota.requestsMemory` | `16Gi` | ResourceQuota `requests.memory`. |
| `envQuota.secrets` | `"100"` | ResourceQuota `secrets`. |
| `leaderElection.enabled` | `true` | Leader election. Required when `replicas` is greater than 1. |
| `metrics.port` | `8443` | Metrics port (TLS). |
| `metrics.readerClusterRole` | `true` | Create the `stackyard-metrics-reader` ClusterRole (`get` on `/metrics`). It binds nothing. Bind it to your scraper. |
| `health.port` | `8081` | Health probe port. |
| `resources.requests.cpu` | `50m` | Manager CPU request. No CPU limit is set. |
| `resources.requests.memory` | `64Mi` | Manager memory request. |
| `resources.limits.memory` | `256Mi` | Manager memory limit. |
| `goMemLimit` | `230MiB` | Value of `GOMEMLIMIT`. Keep it about 10% below the memory limit, or empty to leave it unset. |
| `extraArgs` | `[]` | Extra manager arguments, appended verbatim. |
| `extraObjects` | `[]` | Extra manifests installed with the release. Each entry is a map or a string, rendered as a template. They are installed by whoever runs Helm and are not subject to stackyard's render rules. |
| `podAnnotations` | `{}` | Pod annotations. |
| `nodeSelector` | `{}` | Pod node selector. |
| `tolerations` | `[]` | Pod tolerations. |
| `affinity` | `{}` | Pod affinity. |

## Hardcoded limits

Some of these are fixed in code. Rows that name a flag or a chart value can be changed with it, and the value shown is the default.

| Limit | Value |
| --- | --- |
| Environments, cluster-wide | 400 by default (`maxEnvironments`). Queued Environments are admitted oldest first. Admitted Environments are never evicted by a lower cap. |
| Per-class cap | `DependencyClass.spec.maxEnvironments` |
| Concurrent reconciles | 4 by default (`maxConcurrentReconciles`) |
| EnvironmentRevisions kept per Environment | 5 (applied and desired always kept) |
| `status.inventory` entries | 1000 |
| `status.dependencies` entries | 64 |
| `status.knownOverrides` entries | 48 |
| System components | 32 |
| System dependencies | 16 |
| Environment component overrides | 32 |
| Environment dependency bindings | 16 |
| Environment TTL | at most `720h` |
| ChartPolicy namespaces and systems | 64 each |
| ChartPolicy custom kinds | 16 |
| ChartPolicy rules per custom kind | 16 |
| Egress entries per class | 16 |
| Egress ports per entry | 16 |
| Condition message length | 4000 characters |
| Event message length | 1000 characters |
| Chart render timeout | 10 seconds |
| Rendered manifest size | 1 MiB per manifest, 4 MiB total |
| Chart tarball | 20 MiB decompressed, 2000 files, 5 MiB per file |
| Resolution timeout | 15 minutes (`--resolution-timeout`) |
| Dependency timeout | 5 minutes (`--dependency-timeout`) |
| TTL warning thresholds | 24 hours and 1 hour before expiry |
| Leader failover | about 15 seconds |
| Default ResourceQuota, per environment | pods 50, requests.cpu 8, requests.memory 16Gi, secrets 100, limits.cpu 16, limits.memory 32Gi, requests.storage 50Gi, persistentvolumeclaims 20, services.loadbalancers 0, services.nodeports 0, ingresses 5 |
| Default LimitRange, per container | default request 100m and 128Mi, default limit 500m and 512Mi, max 4 CPU and 8Gi |
| Image lookups | cache: commit-like tags forever, other tags 1 minute |
| GitHub refs | cached 30 seconds, then revalidated with ETags |
