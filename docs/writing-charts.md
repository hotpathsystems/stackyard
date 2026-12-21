# Writing charts for stackyard

**Audience:** application teams who ship a Helm chart in a System's repository and want stackyard to render it into a preview environment.

This page covers what stackyard does with your chart, the values it injects, what it refuses, and the defaults your workloads run under. For the Systems and Environments that point at your chart, see [concepts.md](concepts.md). For access to RBAC and custom resources, see [chart-policy.md](chart-policy.md). For the Ingress rules, see [preview-ingress.md](preview-ingress.md). For dependency bindings such as a database, see [dependencies.md](dependencies.md).

## How stackyard renders a chart

1. stackyard fetches the chart at the commit the Environment pins, from `chartPath` in the System's repository.
2. It renders the chart client-side with the Helm v4 SDK, as a fresh install (`.Release.IsInstall` is true, `.Release.Revision` is 1). There is no cluster access, so `lookup` returns an empty result.
3. Only outputs ending in `.yaml` or `.yml` count. `NOTES.txt` and other files are ignored.
4. The output must be strict YAML. Duplicate keys are errors.
5. Every object is checked against the guardrails in [the refusal table](#what-gets-refused). Violations are reported together in the Environment's `Deployed` condition (up to 20, then a count of the rest), so you can fix them in one pass.
6. The objects are applied in Helm's install order, so a RoleBinding never lands before the Role it points at.

Limits:

| What | Limit |
| --- | --- |
| Render time | 10 seconds |
| One rendered manifest | 1 MiB |
| All rendered manifests together | 4 MiB |
| Chart archive, decompressed | 20 MiB |
| Files in the chart archive | 2000 |
| One file in the chart archive | 5 MiB |

Links, devices and nested archives in the chart archive are rejected. If nothing exists under `chartPath`, the Environment reports `Deployed=False/ChartNotFound` (an external chart archive, a System `chart.url`, that holds no files or answers 404 reports `Resolved=False/ChartNotFound` instead).

Helm hooks are refused. Any object with a `helm.sh/hook` annotation fails the render.

## The values contract

stackyard injects seven values under `.Values.stackyard` into every chart. Your chart can read them, but you should not set them in `values.yaml` expecting them to change.

| Key | Value | Use it for |
| --- | --- | --- |
| `stackyard.environment` | The Environment's name. Also `.Release.Name`. | Labels, names, and per-environment strings. |
| `stackyard.namespace` | The workload namespace, `sy-<8hex>-<environment name>`. Also `.Release.Namespace`. | Setting `metadata.namespace` explicitly, or building cross-object references. |
| `stackyard.image` | `<repository>@sha256:<digest>` for this component. | The `image:` field of every container. |
| `stackyard.bindings.<dependency>` | The name of the binding Secret, `<dependency>-binding`. | Reading connection details from a dependency. |
| `stackyard.host` | The preview host, or `""` when preview Ingress is off. | Guarding Ingress templates. |
| `stackyard.ingressClass` | The cluster's preview ingress class, or `""` when preview is off. | `spec.ingressClassName` on a preview Ingress. |
| `stackyard.clusterPrefix` | `<namespace>-`, for example `sy-9790f43e-shop-checkout-`. | Prefixing the names of ClusterRoles and ClusterRoleBindings. |

### image

Use `stackyard.image` for the primary image:

```yaml
containers:
  - name: frontend
    image: {{ .Values.stackyard.image | quote }}
```

The value is already pinned by digest. How it is chosen is covered in [Images](#images).

You do not have to use it. stackyard pins every declared image after rendering. Declared images are the System component's `image` and its `extraImages`. Write `image: "<repository>:<tag>"` and stackyard rewrites it to `<repository>@sha256:<digest>`, whatever tag or digest the chart wrote. This covers containers and initContainers, in workloads and in custom kinds. A shared chart can use its normal tags, and an init container can run a second declared image.

An image from any other repository is left as written. If it is not pinned by digest, the chart is refused.

### bindings

A dependency named `postgres` in the System's `dependencies` list appears as `stackyard.bindings.postgres`. The value is the name of a Secret in the same namespace. The Secret's keys are listed in [dependencies.md](dependencies.md).

```yaml
{{- $binding := .Values.stackyard.bindings.postgres -}}
env:
  - name: PGHOST
    valueFrom:
      secretKeyRef: {name: {{ $binding | quote }}, key: host}
```

### host guard for Ingress

`stackyard.host` is empty when preview Ingress is off on the cluster. Wrap every Ingress in `{{- if .Values.stackyard.host }}`, so the chart still renders on clusters without previews. The [example chart](#a-complete-minimal-chart) below shows the full template.

Ingress rules are fenced. See [preview-ingress.md](preview-ingress.md).

### clusterPrefix

Cluster-scoped objects must be named with `clusterPrefix`. They are not namespaced, so the namespace cannot keep them apart:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: {{ .Values.stackyard.clusterPrefix | default "" }}informer
```

## Keep the chart installable outside stackyard

Declare an empty `stackyard` map in your chart's `values.yaml`, then use `default ""` on each injected value your chart reads. Without the map, `.Values.stackyard.clusterPrefix` fails with a nil pointer error under plain `helm install`.

```yaml
# values.yaml
stackyard: {}
```

```yaml
name: {{ .Values.stackyard.clusterPrefix | default "" }}informer
```

Outside stackyard the name becomes `informer`. Inside stackyard it becomes `sy-<8hex>-<env>-informer`.

You can also set defaults under `stackyard:` in your chart's `values.yaml`. stackyard's injected values replace them when it renders.

## A shared chart from a Helm repository

Some teams deploy every service with one shared chart and keep only values files in each repo. A component can render that chart directly. Set `chart.url` to the packaged chart and point `chartPath` at the directory holding the repo's values files:

```yaml
components:
  - name: api
    repo: acme/api
    defaultRef: main
    chartPath: deploy/helm            # values files and extra templates, no Chart.yaml
    image: ghcr.io/acme/api
    extraImages: [ghcr.io/acme/api-migrations]
    chart:
      url: https://charts.example.com/charts/service-1.4.0.tgz
      valuesFiles: [values.yaml, dev.yaml]
      templateFiles: ["raw_*.yaml"]
    values:
      namespace: ${stackyard.namespace}
      image: {tag: ${stackyard.commit}}
      hostSuffix: ${stackyard.host}
      ingress: {enabled: false}
```

The manager must allow the URL with `--chart-url-prefix` (Helm value `chartUrlPrefixes`). The archive's sha256 is recorded in each EnvironmentRevision, so a chart republished under the same URL does not change running environments. A new revision with the changed archive is needed for that.

Values are layered in this order, each over the one before:

1. The archive's own `values.yaml`.
2. Each file in `chart.valuesFiles`, in order.
3. The component's `values`, with the `${stackyard.*}` placeholders (`namespace`, `environment`, `commit` and `host`) replaced. `${stackyard.host}` is the preview host, the same value as `.Values.stackyard.host`. A `${stackyard.host}` in `values` is an error when preview Ingress is off, so use it only on clusters that have previews. Any other unknown `${stackyard.*}` is an error too.
4. The injected `stackyard` map.

Files matching `chart.templateFiles` are added to the archive's `templates/` under their base name. A file that would replace one of the archive's templates fails the render, as does a pattern that matches nothing.

Lists replace lists, as in Helm, so overriding one entry of a list in a values file means restating the whole list in `values`.

## Allowed kinds

Without any ChartPolicy, a chart may render only these kinds:

| apiVersion | Kind |
| --- | --- |
| `apps/v1` | Deployment, StatefulSet |
| `v1` | Service, ConfigMap, Secret, PersistentVolumeClaim |
| `batch/v1` | Job, CronJob |
| `policy/v1` | PodDisruptionBudget |
| `autoscaling/v2` | HorizontalPodAutoscaler |

Two more groups of kinds exist, but only when the platform admin allows them:

- `networking.k8s.io/v1` Ingress, only when preview Ingress is on for the cluster. See [preview-ingress.md](preview-ingress.md).
- ServiceAccount, Role, RoleBinding, ClusterRole and ClusterRoleBinding, and custom namespaced resources, through a ChartPolicy. See [chart-policy.md](chart-policy.md).

Everything else, including every cluster-scoped kind, is refused.

## What gets refused

Each row is one guardrail. The message in the condition names the object and the rule.

| Refused | Why | Fix |
| --- | --- | --- |
| A `List` kind | One object per document keeps each object checkable. | Split it into separate documents with `---`. |
| A `helm.sh/hook` annotation | stackyard applies objects itself and does not run hooks. | Make the object a plain resource. |
| A kind not on the allowlist, or cluster-scoped | Cluster-scoped objects belong to the platform. | Use an allowed kind. For RBAC or custom resources, ask for a ChartPolicy. |
| `metadata.namespace` other than the environment namespace | Objects stay in the environment. | Omit it, or use `{{ .Values.stackyard.namespace }}`. |
| A Service with `type` other than `ClusterIP` | Traffic must not leave through a node port or load balancer. | Use `ClusterIP`, and expose the app with a preview Ingress. |
| A Service with `externalIPs` or `loadBalancerIP` | Same reason as above. | Remove the field. |
| A Secret of type `kubernetes.io/service-account-token`, or with the `kubernetes.io/service-account.name` annotation | Creates a long-lived ServiceAccount token. | Use an ordinary Secret. |
| PersistentVolumeClaim `spec.volumeName`, `spec.dataSource` or `spec.dataSourceRef` | Binds to a volume you do not own, or clones one. | Request storage with `resources.requests.storage` and let the cluster provision it. |
| `hostNetwork`, `hostPID` or `hostIPC` | Shares the node's namespaces. | Remove them. |
| `hostPath` volume | Reads the node's filesystem. | Use a ConfigMap, Secret, emptyDir or PVC. |
| A projected `serviceAccountToken` volume | Mounts a token. | Remove it. |
| `hostPort` on a container | Binds a node port. | Remove it, and use a Service. |
| An image not pinned to `@sha256:<64 hex>` | Tags can move. | Declare the repository in the System component's `image` or `extraImages`, or pin it by digest. |
| `privileged: true` | Full host access. | Remove it. |
| `allowPrivilegeEscalation: true` | Lets a process gain privileges. | Set it to `false`. |
| Added capabilities | Extends what the container can do. | Drop all, and add none. |
| A pod that runs as the `stackyard-apply` ServiceAccount | That identity applies every object in the environment. | Give each workload its own ServiceAccount. |
| An Ingress when preview Ingress is off | There is no host to route. | Guard it on `stackyard.host`. |
| An Ingress outside the preview fence | Only the environment's own host may be routed. | See [preview-ingress.md](preview-ingress.md). |
| An RBAC kind the System's ChartPolicy does not allow | The platform has not granted it. | Ask your platform admin to add it. The message names the kind. |
| `ServiceAccount` named `stackyard-apply` | Reserved for stackyard. | Pick another name. |
| RoleBinding named `stackyard-apply`, `stackyard-sa`, `stackyard-rbac` or `stackyard-ceiling` | Reserved for stackyard's own grants. | Pick another name. |
| ClusterRole or ClusterRoleBinding not named with `clusterPrefix` | Keeps cluster objects per environment. | Prefix the name with `{{ .Values.stackyard.clusterPrefix }}`. |
| ClusterRoleBinding named `<clusterPrefix>ceiling` or `<clusterPrefix>rbac-writer` | Reserved for stackyard's grants. | Pick another name. |
| A ClusterRole with `aggregationRule`, or an `rbac.authorization.k8s.io/aggregate-to-*` label | Would add rules to built-in roles such as `admin` and `edit`. | Remove them. |
| A RoleBinding `roleRef` that is not a Role in the namespace, a prefixed ClusterRole, or a ClusterRole a ChartPolicy lists in `bindableClusterRoles` | Binds to something you do not own. | Bind to a Role in the namespace, a prefixed ClusterRole, or ask your admin to list the ClusterRole as bindable. A ClusterRoleBinding may never use a bindable role. |
| A RoleBinding or ClusterRoleBinding subject that is not a ServiceAccount in the environment namespace | Grants to users, groups or other namespaces. | Use a ServiceAccount in the environment namespace. |
| A Role or ClusterRole rule that grants `*` or the API group of a custom kind, when the System's ChartPolicy allows custom kinds | Custom kinds are fenced by their CEL rules, which a broad grant would bypass. | Remove the rule. See [chart-policy.md](chart-policy.md). |
| A custom resource that fails a ChartPolicy rule | The platform's CEL rules fence the kind. | Change the object to satisfy the rule. The rule's message says what it wants. |
| A rendered manifest over the size limits, invalid YAML, or duplicate keys | Keeps rendering bounded and strict. | Fix the template output. |

Refusals are terminal when the chart pins a commit, because the same commit always renders the same way. They are retried on a timer when the chart moves with a branch.

## Images

Each component's image is resolved like this:

1. The commit is the Environment's pin, or the commit of the ref or pull request it names.
2. The image tag is built from the tag template. The default is `sha-{{.Commit}}`, where `.Commit` is the full 40-character commit. CI should push `<image>:sha-<full commit>`.
3. stackyard asks the registry for the digest of that tag. A multi-architecture image resolves to its index digest.
4. The result is injected as `stackyard.image`, as `<repository>@sha256:<digest>`.

The same steps run for each repository in `extraImages`. After rendering, stackyard pins every container image from `image` or `extraImages` to its digest.

The registry host must be on the cluster's allowlist. The default allowlist is `ghcr.io`, `docker.io`, `index.docker.io`, `registry.k8s.io`, `quay.io` and `gcr.io`. Add `*.pkg.dev` hosts such as `europe-docker.pkg.dev` to the allowlist to use Artifact Registry. Private and link-local addresses are refused.

An Environment can set `imageDigest` on a component to skip the registry lookup for that component. The CI setup for building and pushing images is in [ci.md](ci.md).

## Resources, quota and limits

Every workload namespace has these limits. The quota values marked with an asterisk can be changed by the platform admin with `envQuota.*`. The others are fixed.

| Resource | Limit |
| --- | --- |
| Pods | 50 (*) |
| `requests.cpu` | 8 (*) |
| `requests.memory` | 16Gi (*) |
| `count/secrets` | 100 (*) |
| `limits.cpu` | 16 |
| `limits.memory` | 32Gi |
| `requests.storage` | 50Gi |
| PersistentVolumeClaims | 20 |
| Services of type LoadBalancer | 0 |
| Services of type NodePort | 0 |
| Ingresses | 5 (*) |

The `LimitRange` `stackyard-defaults` fills in values for any container that does not set them:

| Setting | Value |
| --- | --- |
| Default CPU and memory request | 100m and 128Mi |
| Default CPU and memory limit | 500m and 512Mi |
| Maximum CPU and memory per container | 4 and 8Gi |

Set `requests` and `limits` on every container anyway. Quota counts requests, and the defaults are rarely what a workload needs.

## Pod security

The workload namespace enforces the Pod Security Standard `restricted`. The API server refuses a pod that does not meet it, so the Deployment never becomes Available. Each container needs:

```yaml
securityContext:
  allowPrivilegeEscalation: false
  readOnlyRootFilesystem: true
  capabilities: {drop: [ALL]}
```

And the pod needs:

```yaml
securityContext:
  runAsNonRoot: true
  runAsUser: 1000
  seccompProfile: {type: RuntimeDefault}
```

Set `automountServiceAccountToken: false` on pods that do not call the Kubernetes API.

If a chart cannot set these, an admin can lower the namespace to `baseline` with the ChartPolicy's `podSecurity` field. See [chart-policy.md](chart-policy.md#pod-security-level-podsecurity).

## Network policies

Every workload namespace starts with default-deny for ingress and egress. stackyard then allows:

| Policy | Allows |
| --- | --- |
| `allow-same-namespace` | Traffic between pods in the namespace, in both directions. |
| `allow-dns` | Egress to DNS pods (`k8s-app=kube-dns`) in `kube-system`, on UDP and TCP 53. |
| `allow-dependencies` | Egress to each dependency's provider, such as a database port. See [dependencies.md](dependencies.md). |
| `allow-ingress-controller` | Ingress from the cluster's preview ingress controller pods, only when preview is on. |

Anything else is denied. Pods cannot reach other namespaces, or the internet, unless the platform admin adds an egress rule through a DependencyClass. If your app calls an external API, ask the platform admin for that egress.

## Readiness

An Environment reports `Ready=True` when:

- every Deployment in the applied objects is Available, and
- every custom resource the ChartPolicy allows passes its ready check. A custom kind with a `ready` expression uses it. Without one, the object is ready when it has no `Ready` condition or its `Ready` condition is `True`.

stackyard does not wait on StatefulSets, Jobs, CronJobs, HorizontalPodAutoscalers or PodDisruptionBudgets. An Environment can report `Ready=True` while they are still starting.

While a Deployment is not ready, `Ready` is `False` with reason `WorkloadsNotAvailable`. The message lists what it is waiting for, in one of these forms:

| Message | Meaning |
| --- | --- |
| `<name> (missing)` | The Deployment is not in the namespace. |
| `<Kind>/<name> (missing)` | A custom resource the chart renders is not in the namespace. |
| `<name> (spec not yet observed)` | The controller has not seen the latest spec. |
| `<name> (ProgressDeadlineExceeded: ...)` | The rollout timed out. The text after the colon is the Kubernetes message. |
| `<name> (not Available)` | The Deployment has not reached Available. |
| `<Kind>/<name> (kind not served)` | A custom resource's kind is not installed on the cluster. |
| `<Kind>/<name> (ready check failed: ...)` | The ready expression returned an error. |
| `<Kind>/<name> (not ready)` | The ready expression returned false. |

While waiting, the check repeats every 10 seconds. Once Ready, it repeats about every 5 minutes.

## A complete minimal chart

This chart renders a Deployment, a Service and an optional preview Ingress. It follows the `frontend` chart in [examples/shop](../examples/shop/charts/frontend). Use it as a starting point.

`Chart.yaml`:

```yaml
apiVersion: v2
name: frontend
version: 0.1.0
```

`templates/deployment.yaml`:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: frontend
  labels: {app: frontend}
spec:
  replicas: 1
  selector:
    matchLabels: {app: frontend}
  template:
    metadata:
      labels: {app: frontend}
    spec:
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        runAsUser: 1000
        seccompProfile: {type: RuntimeDefault}
      containers:
        - name: frontend
          image: {{ .Values.stackyard.image | quote }}
          args: ["netexec", "--http-port=8080"]
          ports:
            - name: http
              containerPort: 8080
          readinessProbe:
            httpGet: {path: /healthz, port: http}
          resources:
            requests: {cpu: 10m, memory: 32Mi}
            limits: {cpu: 200m, memory: 64Mi}
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities: {drop: [ALL]}
```

`templates/service.yaml`:

```yaml
apiVersion: v1
kind: Service
metadata:
  name: frontend
spec:
  selector: {app: frontend}
  ports:
    - name: http
      port: 80
      targetPort: http
```

`templates/ingress.yaml`:

```yaml
{{- /* Only when the cluster has previews on: stackyard then gives a host and class. */}}
{{- if .Values.stackyard.host }}
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: frontend
spec:
  ingressClassName: {{ .Values.stackyard.ingressClass | quote }}
  rules:
    - host: {{ .Values.stackyard.host | quote }}
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: frontend
                port: {name: http}
{{- end }}
```

This chart needs no ChartPolicy, because it renders only allowed kinds. It installs outside stackyard too, because `.Values.stackyard.host` is then unset and the Ingress is skipped. The `image` value is the only one that would be empty outside stackyard; for a plain `helm install`, pass it yourself with `--set stackyard.image=<repository>@sha256:<digest>`, which also creates the `stackyard` map the templates read.

To look at the rendered output locally, run:

```sh
helm template frontend ./charts/frontend \
  --set stackyard.image=ghcr.io/acme/frontend@sha256:0000000000000000000000000000000000000000000000000000000000000000
```

`helm template` does not apply stackyard's guardrails. It only shows what the templates produce.

For a database connection, and for a chart that reads a binding Secret, see [examples/shop-pg](../examples/shop-pg/charts/checkout-api/templates/deployment.yaml).
