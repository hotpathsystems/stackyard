# ChartPolicy: granting RBAC and custom resources to charts

**Audience:** cluster administrators who decide what environment charts may create, and application teams who need a permission a chart cannot render by default.

By default a chart can create only the kinds listed in [writing-charts.md](writing-charts.md#allowed-kinds). It cannot create a ServiceAccount, a Role, a ClusterRole, or any custom resource. A ChartPolicy is the admin-owned object that lifts those limits for a chosen set of Systems, up to a ceiling you write.

## Why ChartPolicy exists

A chart is code from a repository, and the manager applies whatever the chart renders. Without a limit, any environment could grant itself cluster-admin. ChartPolicy keeps two decisions with the platform:

1. Which kinds a System's charts may create.
2. The most permission those objects may carry, expressed as a ceiling ClusterRole.

stackyard enforces the first in rendering. The Kubernetes API server enforces the second, because the apply identity of each environment holds only the ceiling's permissions. A chart that asks for more is refused by the API server, not by stackyard's own checks.

ChartPolicy requires `policies.install=true`, which is the default. With it set to `false`, the chart does not install the admission policies or the RBAC that ChartPolicy grants need, and no ChartPolicy can grant anything. The install settings are in [install.md](install.md).

## RBAC kinds: allowKinds

A ChartPolicy selects Systems and lists the RBAC kinds they may create:

```yaml
apiVersion: stackyard.dev/v1alpha1
kind: ChartPolicy
metadata:
  name: informer
spec:
  selector:
    namespaces: [team-a]
    systems: [informer]          # optional; narrows to these System names
  allowKinds:
    - ServiceAccount
    - Role
    - RoleBinding
    - ClusterRole
    - ClusterRoleBinding
  ceilingClusterRole: stackyard-ceiling-informer
```

| Field | Rule |
| --- | --- |
| `selector.namespaces` | Required, 1 to 64 entries. The namespaces of the Systems the policy applies to. |
| `selector.systems` | Optional, up to 64 entries. When set, only these System names in those namespaces match. |
| `allowKinds` | Any of `ServiceAccount`, `Role`, `RoleBinding`, `ClusterRole`, `ClusterRoleBinding`. Nothing else. |
| `ceilingClusterRole` | Required if `customKinds` is set or any kind except ServiceAccount is allowed. Must not be set when only ServiceAccount is allowed. Must start with `stackyard-ceiling-`. |
| `customKinds` | Covered below. Requires a ceiling. |
| `bindableClusterRoles` | Optional, up to 16 names. Covered in [Bindable ClusterRoles](#bindable-clusterroles). |

The CRD rejects a policy that breaks these rules. CRDs, webhooks, and every other cluster-scoped kind cannot be allowed.

### Bindable ClusterRoles

Some roles already exist in the cluster, such as the `agones-sdk` ClusterRole of Agones. A chart cannot name them in a `roleRef`, because they lack the environment prefix. List them in `bindableClusterRoles` and a chart's RoleBinding may reference them.

- Only a RoleBinding may use them. The grant stays inside the environment namespace. A ClusterRoleBinding to one is still refused.
- You create the ClusterRole. stackyard does not.
- The CRD refuses `stackyard-*`, `system:*`, `*-ceiling`, `*-rbac-writer`, `cluster-admin`, `admin` and `edit`.
- `RoleBinding` must be in `allowKinds`.
- The ceiling must grant every rule of each bindable role. The ceiling may not hold `bind` (see below), so Kubernetes' escalation check wants the apply identity to hold the rules itself. If the ceiling is short, the binding is reported as `Deployed=False/ApplyForbidden`.

A chart's own Roles still may not name a fenced custom group. A bindable ClusterRole is how a chart gets such access. For example, a traffic director needs to patch Agones GameServers and create allocations:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: gs-allocate            # you make this one
rules:
  - apiGroups: [allocation.agones.dev]
    resources: [gameserverallocations]
    verbs: [create]
  - apiGroups: [agones.dev]
    resources: [gameservers]
    verbs: [get, list, watch, patch]
---
apiVersion: stackyard.dev/v1alpha1
kind: ChartPolicy
metadata:
  name: agones
spec:
  selector: {namespaces: [team]}
  allowKinds: [RoleBinding]
  bindableClusterRoles: [agones-sdk, gs-allocate]
  ceilingClusterRole: stackyard-ceiling-agones   # must also grant the rules of both roles
```

The chart then has a RoleBinding with `roleRef: {kind: ClusterRole, name: agones-sdk}` and a ServiceAccount of the environment as subject.

### Combining policies

Several ChartPolicies can match one System. Their `allowKinds` and `bindableClusterRoles` are unioned, and `podSecurity: baseline` on any of them applies. Their ceilings are never merged:

- If two matching policies name different ceilings, the System fails with `Resolved=False/PolicyConflict`. The message names the policies and the ceilings.
- If the same custom kind is allowed by two matching policies, the System fails with `PolicyConflict`.

### The ceiling ClusterRole

The ceiling is an ordinary ClusterRole that you write and own. It is the most any environment of the matching Systems may grant. Each environment's apply identity holds the ceiling, so the API server refuses any Role or ClusterRole that exceeds it. A refused object is reported as `Deployed=False/ApplyForbidden`.

stackyard checks the ceiling before using it. It must:

- have the name prefix `stackyard-ceiling-`;
- carry the label `stackyard.dev/ceiling: "true"`;
- have no `aggregationRule`;
- have no `*` in `apiGroups`, `resources` or `verbs`;
- have none of the verbs `escalate`, `bind` or `impersonate`;
- have no `nonResourceURLs`.

A ceiling that fails any of these gives `Resolved=False/PolicyCeilingInvalid`. A ceiling that does not exist gives `Resolved=False/PolicyCeilingMissing`, and the check is retried every 30 seconds. In both cases the environment's grants are removed before the reconcile stops. The ceiling is watched, so fixing it wakes the Environments that use it.

A minimal ceiling that lets charts read pods:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: stackyard-ceiling-informer
  labels:
    stackyard.dev/ceiling: "true"
rules:
  - apiGroups: [""]
    resources: [pods]
    verbs: [get, list, watch]
```

[examples/informer/ceiling.yaml](../examples/informer/ceiling.yaml) is this file with comments.

## What stackyard creates for grants

For each environment, stackyard converges the bindings below. It creates only the ones the policy needs and deletes the rest, so narrowing a policy removes what it no longer allows.

| Object | Scope | Binds | Created when |
| --- | --- | --- | --- |
| `stackyard-sa` | RoleBinding in the environment namespace | ClusterRole `stackyard-env-sa` | `ServiceAccount` is allowed. Lets the apply identity write ServiceAccounts in its namespace. |
| `stackyard-rbac` | RoleBinding in the environment namespace | ClusterRole `stackyard-env-rbac` | `Role` or `RoleBinding` is allowed. Lets it write Roles and RoleBindings in its namespace. |
| `stackyard-ceiling` | RoleBinding in the environment namespace | The ceiling | `Role`, `RoleBinding` or a custom kind is allowed. |
| `<ns>-rbac-writer` | ClusterRoleBinding | ClusterRole `stackyard-env-rbac-writer` | `ClusterRole` or `ClusterRoleBinding` is allowed. Lets it write cluster RBAC objects named with its prefix. |
| `<ns>-ceiling` | ClusterRoleBinding | The ceiling | `ClusterRole` or `ClusterRoleBinding` is allowed. |

`<ns>` is the environment's workload namespace, for example `sy-9790f43e-shop`. Every binding is labelled with the environment's UID, and stackyard only deletes or changes objects that carry its own label. A binding with one of these names that lacks the label belongs to someone else. stackyard refuses to take it over and reports `Deployed=False/GrantsFailed` or `ClusterObjectConflict`.

Charts may not render objects with these names. Those are listed in [writing-charts.md](writing-charts.md#what-gets-refused).

## Selecting Systems

A policy applies to a System when the System's namespace is in `selector.namespaces`, and either `selector.systems` is empty or it lists the System's name. The match happens on every reconcile, so adding a new System to a selected namespace is enough to bring it under the policy.

Name the `selector.namespaces` after the namespaces where your Systems live, not after the environments' workload namespaces.

## Pod security level: podSecurity

The workload namespace enforces the Pod Security Standard `restricted` by default. Set `podSecurity: baseline` for Systems whose pods cannot meet it, such as a chart that offers no `securityContext` setting, or a pod that gets a sidecar injected by an operator you do not control:

```yaml
spec:
  selector: {namespaces: [games]}
  podSecurity: baseline
```

`baseline` still refuses privileged pods, host namespaces, host paths and host ports, and stackyard's render checks still refuse privileged containers, an explicit `allowPrivilegeEscalation: true` and added capabilities. It is still a real weakening: pods may run as root, keep the default capabilities, run without a seccomp profile, and leave privilege escalation unset, so setuid binaries work. That applies to every pod in the namespace, including pods an operator creates for a custom kind.

Because `baseline` on any matching policy wins, give such a policy a `selector.systems` list rather than selecting whole namespaces. stackyard always sets the namespace's `warn` and `audit` Pod Security labels to `restricted`, so pods that would fail `restricted` still show as API warnings and audit events. The enforced level is a namespace label: a policy change updates it on the next reconcile, and running pods are not restarted.

## Custom kinds

A custom kind lets a chart create a namespaced resource from a CRD, fenced by CEL rules that you write.

```yaml
customKinds:
  - kind: external-secrets.io/v1/ExternalSecret
    rules:
      - expression: "has(object.spec.secretStoreRef) && object.spec.secretStoreRef.name == 'pr-envs'"
        message: "secretStoreRef must be the ClusterSecretStore pr-envs"
    ready: "has(object.status) && has(object.status.conditions) && object.status.conditions.exists(c, c.type == 'Ready' && c.status == 'True')"
```

### Kind format

`kind` is `<group>/<version>/<Kind>`, for example `traefik.io/v1alpha1/IngressRoute`. The group must contain a dot, and it must not be one of these:

- `*.k8s.io` or `*.kubernetes.io` (the `*.x-k8s.io` groups are allowed);
- `stackyard.dev`.

Cluster-scoped kinds cannot be allowed. A custom kind whose CRD is not installed on the cluster is refused at render time, with a message saying so. That refusal polls every 30 seconds, so the chart works once the CRD appears.

### Rules and CEL variables

Each rule has an `expression`, which must evaluate to a boolean, and a `message`. Up to 16 rules per kind. Every rule must be true for every object of the kind. A rule that is false refuses the chart with `RenderRejected`, and its `message` is shown.

These variables are available in `expression`:

| Variable | Type | Value |
| --- | --- | --- |
| `object` | map | The rendered object. `metadata.namespace` is already set to the environment namespace. |
| `environment` | string | The Environment's name. |
| `system` | string | `<namespace>/<name>` of the System, for example `team-a/shop`. |
| `previewHost` | string | The environment's preview host, or `""` when preview Ingress is off. |
| `previewDomain` | string | The preview domain, or `""` when preview Ingress is off. |

The CEL string extension is available. Each rule has a cost limit of 1,000,000, so a rule that is too expensive is refused.

### Ready expression

`ready` is optional. It is a CEL expression over `object` only, evaluated against the live object read through the environment's apply identity.

- With a `ready` expression, the object is ready when the expression is true. An expression that errors reports `(ready check failed: ...)`, and the environment is not ready.
- Without one, the default applies. The object is ready when it has no `status.conditions`, or no `Ready` condition, or its `Ready` condition is `True`. Malformed conditions are not ready.

Write a `ready` expression for any kind whose controller sets status after creation. Otherwise a fresh object with no status looks ready. An IngressRoute has no status, so the default is right for it.

### Custom kinds need the ceiling

Custom kinds are written through the ceiling. The ceiling must grant the verbs stackyard uses on those resources: `get`, `create`, `patch` and `delete`. The `get` verb is needed for the ready check. The presets in [examples/chartpolicy](../examples/chartpolicy) follow this.

### Refusals for custom kinds

| Refused | Result |
| --- | --- |
| Kind not allowed by the policy | `RenderRejected`, naming the kind. |
| Cluster-scoped kind | `RenderRejected`. Only namespaced custom kinds can be allowed. |
| CRD not installed | `RenderRejected`, polled every 30 seconds. |
| A rule that is false | `RenderRejected`, showing the rule's `message`. |
| A rule that does not compile, or does not return a boolean | `Resolved=False/PolicyRuleInvalid`. |
| A chart Role or ClusterRole that grants `*` or a custom kind's API group, when the policy allows custom kinds | `RenderRejected`. The rule is `custom-kind-grant`. |

## Presets

[examples/chartpolicy](../examples/chartpolicy) holds three ready-to-apply ChartPolicies. Each file contains the ceiling ClusterRole and the ChartPolicy.

| File | Kind | What the rules fence |
| --- | --- | --- |
| `external-secret.yaml` | `external-secrets.io/v1/ExternalSecret` | One ClusterSecretStore, `pr-envs`. Keys under `pr-envs/<system>/`, with no `..`. No `sourceRef`, no `find`, no `templateFrom`, no `target.manifest`. The target must be the object's own Secret, created with `creationPolicy: Owner` or unset. Requires a `Ready` condition. |
| `traefik-ingressroute.yaml` | `traefik.io/v1alpha1/IngressRoute` | The match must be exactly ``Host(`<previewHost>`)``, optionally with a `PathPrefix`. Services and middlewares must be in the same namespace. Entry point `websecure` only. `tls` must be empty. Requires preview Ingress on. |
| `agones-fleet.yaml` | `agones.dev/v1/Fleet` | `portPolicy: None`, at most 10 replicas, no host namespaces, no `hostPath`, no `hostPort`, images pinned by digest, no privileged containers. Ready when the ready replicas meet the requested count. Needs Agones 1.60 or later, or the `PortPolicyNone` feature gate on older releases. |

Before you apply a preset, edit these:

- `selector.namespaces`. The presets use `team-a` as a placeholder.
- The ExternalSecret preset's store name (`pr-envs`) and key prefix (`pr-envs/<system>/`). Because `system` is `<namespace>/<name>`, a System `shop` in `team-a` uses keys under `pr-envs/team-a/shop/`.
- The IngressRoute preset's entry point (`websecure`).
- The Fleet preset's replica cap.

Then apply the file:

```sh
kubectl apply -f examples/chartpolicy/external-secret.yaml
```

## Policy changes and revocation

Policies are read on every reconcile. Changes take effect on the next one.

**Narrowing or removing a policy.** The next reconcile:

1. deletes the applied RBAC objects, and custom resources, whose kind is no longer allowed. Only objects carrying the environment's label are deleted;
2. removes the grant bindings the policy no longer justifies;
3. emits a Warning event `PolicyRevoked` that lists what it deleted;
4. refuses the chart's now-disallowed kinds with `Deployed=False/RenderRejected`.

Revocation runs even when the render is then refused, so withdrawing a permission removes it.

**Widening a policy or a ceiling.** Refused objects that now fit are applied on the next retry. A ceiling change wakes the Environments that use it.

**Changing a binding's ceiling.** A `roleRef` cannot change in place, so stackyard deletes and recreates the binding.

**Deleting an Environment.** Teardown removes the environment's cluster-scoped grants, `<ns>-ceiling` and `<ns>-rbac-writer`, before releasing the finalizer. They live outside the namespace, so deleting the namespace alone does not remove them.

## Conditions and events specific to policy

| Condition | Reason | Meaning |
| --- | --- | --- |
| `Resolved=False` | `PolicyConflict` | Matching policies name different ceilings, or allow the same custom kind. Terminal until the policies change. |
| `Resolved=False` | `PolicyRuleInvalid` | A custom kind's rule or `ready` expression does not compile, or its `kind` is malformed. |
| `Resolved=False` | `PolicyCeilingMissing` | The named ceiling ClusterRole does not exist. Retried every 30 seconds. |
| `Resolved=False` | `PolicyCeilingInvalid` | The ceiling fails the checks in [The ceiling ClusterRole](#the-ceiling-clusterrole). Retried every 30 seconds. |
| `Deployed=False` | `ApplyForbidden` | The API server refused an RBAC or custom object because it exceeds the ceiling. The message names the object. Retried every 30 seconds, and the ceiling watch wakes it. |
| `Deployed=False` | `GrantsFailed` | stackyard could not write the grant bindings. |
| `Deployed=False` | `ClusterObjectConflict` | A cluster-scoped object the chart renders already exists without this environment's label. It is never taken over. Retried every minute. |
| `Deployed=False` | `RBACPropagating` | An RBAC object was refused within 30 seconds of the namespace's creation. stackyard retries, because RBAC has not propagated yet. |
| `Deployed=False` | `RenderRejected` | The chart uses a kind the policy does not allow, or fails a custom-kind rule. |
| `Deprovisioned=False` | `TeardownFailed` | Deleting the environment's cluster-scoped objects failed. The finalizer stays until it succeeds. |

Events: `PolicyRevoked` (Warning) on revocation, and `Orphaned` (Warning) when an environment with `stackyard.dev/orphan-on-delete` is deleted, which lists any grant bindings it leaves behind. The full list of reasons is in [operations.md](operations.md).

## Worked example: a pod informer

[examples/informer](../examples/informer) has three charts that show the policy at work. Its `policy.yaml` selects `e2e-team`, so change `selector.namespaces` to your namespace before applying it.

**`informer`** creates a ServiceAccount, a ClusterRole, a ClusterRoleBinding and a Deployment. The ClusterRole gives `get`, `list` and `watch` on pods across the cluster. The ceiling allows exactly that, so the chart is applied and the Environment becomes Ready. The ClusterRole is named with `clusterPrefix`, which is required for cluster objects.

**`informer-namespaced`** creates a ServiceAccount, a Role and a RoleBinding that read pods in the environment namespace. The Role is not cluster-scoped, so it needs no prefix. The ceiling bounds it through the `stackyard-ceiling` RoleBinding.

**`informer-secrets`** asks for `get`, `list` and `watch` on pods and Secrets, cluster-wide. The ceiling does not grant Secrets, so the API server refuses the ClusterRole. The Environment reports `Deployed=False/ApplyForbidden`, and the message names the ClusterRole.

## Worked example: custom kinds

[examples/custom-kinds](../examples/custom-kinds) pairs with the ExternalSecret and IngressRoute presets above. Apply the presets first, changing the namespace in each to match the Systems in `system.yaml`.

- **`secret-ok`** renders an ExternalSecret whose remote key is `pr-envs/<namespace>/secret-ok/db`. It satisfies every rule in the ExternalSecret preset, so it renders, and the ExternalSecret's `Ready` condition decides readiness.
- **`secret-foreign`** renders an ExternalSecret for `other-team/prod/db`. The key is outside the System's prefix, so the chart fails with `RenderRejected` and the message `spec.data remoteRef.key must start with pr-envs/<system>/ and not contain ..`.
- **`route-ok`** renders an IngressRoute that matches only `Host(`{{ .Values.stackyard.host }}`)`. It needs preview Ingress on, so `stackyard.host` is set.
- **`route-foreign`** adds `|| Host(`evil.example.com`)` to the match. The rule refuses it with `RenderRejected`.

Each example chart carries a comment saying which preset it needs.
