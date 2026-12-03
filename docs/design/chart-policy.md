# ChartPolicy: admin-granted RBAC for environment charts

Status: proposed for v0.2. It extends `docs/design/v0.1.md`, and where the two conflict, this document wins for RBAC kinds.

## Problem

v0.1 refuses ServiceAccount, Role, RoleBinding, ClusterRole and ClusterRoleBinding in rendered charts. That blocks real apps: a pod informer watching its own namespace, or a component that watches or allocates resources cluster-wide (for example GameServers).

Self-hosting doesn't remove the need for limits. Two reasons:

- The manager applies whatever a chart renders, so unlimited RBAC would hand every Environment author cluster-admin.
- Fork-PR environments (v0.3) run untrusted code.

The default stays strict. An admin can grant more per System.

## API: `ChartPolicy` (cluster-scoped, admin-owned)

```yaml
apiVersion: stackyard.dev/v1alpha1
kind: ChartPolicy
metadata: { name: game-backend }
spec:
  selector:
    namespaces: [team-game]        # System namespaces this policy applies to (required, min 1)
    systems: [shop]                # optional: narrow to these System names within those namespaces
  allowKinds:                      # subset of the closed set below
    - ServiceAccount
    - Role
    - RoleBinding
    - ClusterRole
    - ClusterRoleBinding
  ceilingClusterRole: stackyard-ceiling-game-backend   # required if any kind but ServiceAccount is allowed, and rejected if only ServiceAccount is; must start with "stackyard-ceiling-"
```

- **Kinds.** `allowKinds` is a closed enum: `ServiceAccount`, `Role`, `RoleBinding`, `ClusterRole`, `ClusterRoleBinding`. Namespaced custom resources are allowed separately through `customKinds`, each kind fenced by admin-written CEL rules (README, "Charts that need custom resources"). CRDs, webhooks, APIServices, PriorityClasses and other cluster-scoped kinds are never allowable. Those belong to cluster infrastructure, not environments.
- **Combining policies.** Several policies can match one System. Their allowed kinds are the union.
- **Ceilings.** If matching policies name different ceilings, the System is refused with `PolicyConflict`. Ceilings are never merged, because a merge would be an escalation nobody wrote.
- **Validation (CEL).**
  - `ClusterRole`/`ClusterRoleBinding` in `allowKinds` require `ceilingClusterRole`.
  - `Role`/`RoleBinding` also require it, because the ceiling bounds namespaced Roles too.
  - `ceilingClusterRole` must start with `stackyard-ceiling-`.
- **The ceiling ClusterRole.** It's an ordinary ClusterRole the admin writes. It is the maximum any environment of the selected Systems can grant. Kubernetes' RBAC escalation check enforces it: the environment's apply identity holds exactly the ceiling (plus the base `stackyard-env-apply` kinds), so the API server refuses any Role or ClusterRole with more.

**No matching policy means exactly the v0.1 behaviour.** The status of the policy decision is reported on the Environment.

## Values contract addition

`stackyard.clusterPrefix` = `<env namespace>-` (for example `sy-9790f43e-bob-shop-`). Charts name cluster-scoped objects `{{ .Values.stackyard.clusterPrefix | default "" }}<name>`, so the same chart installs unchanged outside stackyard.

## Render validation (when a kind is allowed by policy)

The existing validate-and-fail rules still apply. These are added for RBAC kinds:

| Kind | Rule |
|---|---|
| ServiceAccount | Must not be named `stackyard-apply`. |
| Role | Must be in the env namespace. No further checks: the ceiling bounds it at apply time. |
| RoleBinding | `roleRef` is either a Role in the env namespace, or a ClusterRole whose name starts with `clusterPrefix`. Subjects may only be ServiceAccounts in the env namespace; no users or groups. |
| ClusterRole | Name must start with `clusterPrefix`. No `aggregationRule`. No `rbac.authorization.k8s.io/aggregate-to-*` labels, because those would inject rules into built-in roles such as `admin`/`edit`. |
| ClusterRoleBinding | Name starts with `clusterPrefix`. `roleRef` is a ClusterRole named with `clusterPrefix`. Subjects may only be ServiceAccounts in the env namespace. |
| Any kind outside the policy | Refused with the message: `<Kind> not allowed for System <ns>/<name>; ask your platform admin to add it to a ChartPolicy`. |

## Apply identity

The per-environment `stackyard-apply` ServiceAccount gets these grants when a policy allows RBAC kinds:

- **RoleBinding to the ceiling in its own namespace,** if any namespaced RBAC kind is allowed. The apply SA needs `create`/`update`/`patch`/`delete` on roles, rolebindings and serviceaccounts in its namespace. Add these to a new `stackyard-env-rbac` ClusterRole, bound per namespace.
- **ClusterRoleBinding `<envns>-ceiling` to the ceiling,** if cluster kinds are allowed.
- **ClusterRoleBinding `<envns>-rbac-writer` to `stackyard-env-rbac-writer`,** if cluster kinds are allowed. That ClusterRole grants `create`/`update`/`patch`/`delete`/`get` on `clusterroles` and `clusterrolebindings`.
- **A ValidatingAdmissionPolicy limits apply SAs.** It matches `system:serviceaccount:sy-*:stackyard-apply` and restricts them to ClusterRoles and ClusterRoleBindings named with *their own* namespace prefix, where the namespace is taken from the username. ClusterRoleBinding roleRefs must also carry that prefix, and subjects must be in that namespace. This is the backstop for the render validation.

## Manager RBAC changes

- `bind` on ClusterRoles named `stackyard-env-rbac` and `stackyard-env-rbac-writer`.
- `bind` on ceiling ClusterRoles. These can't be listed by resourceName in advance, so `bind` is granted on clusterroles generally and the manager-scope VAP restricts it: any RoleBinding or ClusterRoleBinding the manager creates must have a roleRef name in {`stackyard-env-apply`, `stackyard-env-rbac`, `stackyard-env-rbac-writer`} or starting with `stackyard-ceiling-`.
- Manager-created ClusterRoleBindings must be named `sy-*` and carry the env-uid label.
- `create`/`delete` on clusterrolebindings, restricted by the same VAP.

## Lifecycle

- **Inventory.** It records cluster-scoped objects (empty namespace).
- **Prune.** It handles cluster-scoped objects with the same label and UID checks.
- **Teardown.** It deletes the environment's cluster-scoped objects and its two ClusterRoleBindings before releasing the finalizer. Namespace deletion does not remove them. As a safety sweep, it also deletes any ClusterRole or ClusterRoleBinding labelled with this env UID.
- **Policy removed or narrowed.** The next reconcile deletes the applied RBAC objects (of any of the five kinds, namespaced or cluster-scoped, label and UID checked) whose kind is no longer allowed, then revokes the apply identity's grants, raises a Warning Event `PolicyRevoked` listing what it deleted, and refuses the chart's now-disallowed kinds with `RenderRejected`. (Earlier drafts kept applied objects; leaving permissions in place that an admin just withdrew was wrong.)
- **New conditions and reasons:**
  - `Deployed=False/ApplyForbidden`: the API server refused an RBAC object because it exceeds the ceiling. The message names the object.
  - `Resolved=False/PolicyConflict`.

## Implementation notes

Where the implementation made a choice the sections above leave open:

- **Reasons.** `Resolved=False/PolicyCeilingMissing` when the named ceiling ClusterRole does not exist (ceilings are watched; a 30s poll is the backstop). `Deployed=False/GrantsFailed` when the manager cannot write the grant bindings. `ApplyForbidden` is only for refused RBAC objects (any other Forbidden is `ApplyFailed`, or `RBACPropagating` inside the 30s after namespace creation); the message names the object, and the reconcile is retried on a 30s timer, not with backoff, because an admin can widen the ceiling.
- **Binding names.** Namespaced: RoleBindings `stackyard-rbac` (to `stackyard-env-rbac`) and `stackyard-ceiling` (to the ceiling, only if Role or RoleBinding is allowed). Cluster: ClusterRoleBindings `<envns>-rbac-writer` and `<envns>-ceiling`. `stackyard-rbac` is bound if ServiceAccount, Role or RoleBinding is allowed. Charts may not render RoleBindings named `stackyard-apply`, `stackyard-rbac` or `stackyard-ceiling`, or ClusterRoleBindings named `<clusterPrefix>ceiling` or `<clusterPrefix>rbac-writer`.
- **`get` is added** to the verbs of both new ClusterRoles (prune reads before it deletes). A ServiceAccount alone needs no ceiling (the CEL rule only requires one for the other four kinds).
- **Who deletes.** The manager, not the apply identity, deletes cluster-scoped objects (prune and teardown), so a policy that no longer grants the writer role cannot strand them. Its `delete` on ClusterRoles and ClusterRoleBindings, and `get`/`list` on both (the ceiling check, the label sweep), are confined by the same manager VAP to `sy-*` objects carrying the environment-uid label.
- **Revocation.** Grants are converged on every reconcile, before rendering, so narrowing a policy revokes them even when the render is then refused. A chart that was applied and whose RBAC kinds are no longer allowed is re-rendered on the next reconcile (and refused) even if its revision did not change.
- **Cluster-scoped objects carry no namespace.** `metadata.namespace` on a ClusterRole or ClusterRoleBinding is cleared by validation.
- **Ceiling semantics.** The apply identity also holds `stackyard-env-apply`, so a namespaced Role can always grant what that role grants in the namespace (for example Secrets); only permissions beyond the base role and the ceiling are refused.

## Review hardening

Where this section and the ones above disagree, this one wins.

- **Ceiling vetting.** The ceiling ClusterRole must carry the label `stackyard.dev/ceiling: "true"`, have no `aggregationRule`, no `*` in apiGroups, resources or verbs, none of the verbs `escalate`, `bind`, `impersonate`, and no `nonResourceURLs`. Otherwise the System is `Resolved=False/PolicyCeilingInvalid`. `PolicyConflict`, `PolicyCeilingMissing` and `PolicyCeilingInvalid` all fail closed: the environment's grants are removed before the reconcile stops. The ceiling is watched (label-selected cache), so fixing or widening it wakes the Environments; the timer is a backstop. No admission backstop on the ceiling itself: admins write ClusterRoles through their own RBAC, which the apply-identity policy does not govern.
- **ServiceAccount split.** `stackyard-env-sa` (RoleBinding `stackyard-sa`, bound when ServiceAccount is allowed) holds only ServiceAccount writes; `stackyard-env-rbac` (RoleBinding `stackyard-rbac`, bound when Role or RoleBinding is allowed) holds Role and RoleBinding writes. A ServiceAccount-only policy cannot write Roles. A ceiling on such a policy is rejected by the CRD and ignored by the controller.
- **Manager VAP is exact.** Whatever the manager binds, the only subject is the `stackyard-apply` ServiceAccount of the namespace the binding is for, and its ClusterRoleBindings can only be `<sy-namespace>-ceiling` (to a `stackyard-ceiling-*` role) and `<sy-namespace>-rbac-writer` (to `stackyard-env-rbac-writer`). CEL cannot check that the namespace exists and carries the label; the binding only helps the apply identity of that namespace.
- **Apply-identity VAP** also refuses a ClusterRole with an `aggregationRule` or `aggregate-to-*` / `kubernetes.io/bootstrapping` labels (create and update).
- **`policies.install=false` is fail-safe.** The unrestricted `bind` and the ClusterRoleBinding and ClusterRole write rights live in a separate ClusterRole (`stackyard-manager-chartpolicy`) that the chart installs only with the admission policies. Without them the manager keeps the v0.1 `bind` on `stackyard-env-apply` alone, ChartPolicy cannot grant anything (`GrantsFailed`), and everything else works.
- **No stealing.** A cluster-scoped object a chart renders that already exists without this environment's UID label is refused (`Deployed=False/ClusterObjectConflict`, retried every minute), never applied over. Teardown and the sweep only delete objects carrying the label.
- **Changed ceiling.** roleRef is immutable, so a binding whose ceiling changed is deleted and recreated.
- **`ApplyForbidden`** is only for RBAC kinds, retried on a timer (no error backoff) and woken by the ceiling watch; any other Forbidden is `ApplyFailed` or `RBACPropagating`.
- **Namespace gone or terminating:** grants are not touched; the reconcile falls through to the namespace path. A fail-closed stop is the exception: it still deletes the cluster-scoped `<envns>-ceiling` and `<envns>-rbac-writer` bindings, which outlive the namespace.
- **Unreadable policy fails closed too.** A ChartPolicy list error or a ceiling read error (anything but NotFound) is `Resolved=False/ResolveFailed`: the grants are revoked, the error is returned for retry, and the message carries no raw error.
- **Grant bindings are never taken over.** A grant binding whose name is one of the manager's but that lacks the environment's UID label is `Deployed=False/ClusterObjectConflict` (retried every minute), not deleted or overwritten.
- **Apply order.** Rendered objects are applied in Helm's install order, so a RoleBinding or ClusterRoleBinding never precedes its Role or ClusterRole.
- **Teardown failure** (deleting cluster-scoped objects) is `Deprovisioned=False/TeardownFailed` with an Event and the `ClusterRBACDelete` metric; the finalizer stays. An orphaned environment's Event lists the grant bindings it leaves.

## Out of scope

- Allowing CRDs, webhooks, or arbitrary cluster-scoped kinds.
- Per-Environment overrides. Policy is per System and admin-owned only.

## Done-checks

- **envtest:**
  - The validator, with a row per rule above, including aggregate labels and `aggregationRule`.
  - Selector matching and union.
  - `PolicyConflict`.
  - The VAPs: an apply SA can't create an unprefixed or other-env ClusterRole; the manager can't bind `cluster-admin`.
  - The ceiling: a Role exceeding it gets `ApplyForbidden`.
- **kind e2e:**
  - A System with a ChartPolicy and a chart that ships SA + ClusterRole + ClusterRoleBinding (pods get/list/watch cluster-wide, ceiling = pods read) reaches Ready. A SubjectAccessReview shows the env's `informer` SA can list pods cluster-wide.
  - The same chart asking for `secrets` gets `ApplyForbidden`.
  - The same System without a policy gets `RenderRejected`.
  - A namespaced Role/RoleBinding chart works.
  - Deleting the Environment removes its ClusterRole and ClusterRoleBindings.
