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
  ceilingClusterRole: stackyard-ceiling-game-backend   # required if any RBAC kind is allowed; must start with "stackyard-ceiling-"
```

- **Kinds.** `allowKinds` is a closed enum: `ServiceAccount`, `Role`, `RoleBinding`, `ClusterRole`, `ClusterRoleBinding`. CRDs, webhooks, APIServices, PriorityClasses and other cluster-scoped kinds are never allowable. Those belong to cluster infrastructure, not environments.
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
- **Policy removed or narrowed.** The next reconcile refuses the now-disallowed kinds with `RenderRejected`. Already-applied cluster objects stay until the Environment is deleted or the chart drops them, so a policy edit never deletes running permissions.
- **New conditions and reasons:**
  - `Deployed=False/ApplyForbidden`: the API server refused an RBAC object because it exceeds the ceiling. The message names the object.
  - `Resolved=False/PolicyConflict`.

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
