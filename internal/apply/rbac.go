package apply

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

const (
	// The ClusterRoles of the apply identity's RBAC-writing grants
	// (config/rbac/env-rbac-clusterroles.yaml).
	SAClusterRole         = "stackyard-env-sa"
	RBACClusterRole       = "stackyard-env-rbac"
	RBACWriterClusterRole = "stackyard-env-rbac-writer"

	// The RoleBindings the manager makes in the environment namespace. Charts
	// may not render these names (internal/render).
	nsSABinding      = "stackyard-sa"
	nsRBACBinding    = "stackyard-rbac"
	nsCeilingBinding = "stackyard-ceiling"

	rbacGroup = "rbac.authorization.k8s.io"
)

// ErrClusterObjectConflict means a cluster-scoped object a chart renders
// already exists and belongs to something else.
var ErrClusterObjectConflict = errors.New("cluster-scoped object exists and is not owned by this environment")

// Grants is what a ChartPolicy gives an environment's apply identity, on top
// of stackyard-env-apply. The zero value grants nothing.
type Grants struct {
	// Ceiling is the ceiling ClusterRole (empty if the policy has none).
	Ceiling string
	// ServiceAccounts lets it write ServiceAccounts in its namespace.
	ServiceAccounts bool
	// Roles lets it write Roles and RoleBindings in its namespace, and holds
	// the ceiling there.
	Roles bool
	// Cluster lets it write ClusterRoles and ClusterRoleBindings, and holds the ceiling cluster-wide.
	Cluster bool
	// Custom lets it write the policy's custom kinds in its namespace: holds the ceiling there.
	Custom bool
}

// GrantsFor derives Grants from the kinds a policy allows and whether it
// allows any custom kinds (those are written through the ceiling).
func GrantsFor(kinds []v1.ChartKind, custom bool, ceiling string) Grants {
	has := func(k ...v1.ChartKind) bool {
		return slices.ContainsFunc(k, func(c v1.ChartKind) bool { return slices.Contains(kinds, c) })
	}
	return Grants{
		Ceiling:         ceiling,
		ServiceAccounts: has(v1.ChartKindServiceAccount),
		Roles:           has(v1.ChartKindRole, v1.ChartKindRoleBinding),
		Cluster:         has(v1.ChartKindClusterRole, v1.ChartKindClusterRoleBinding),
		Custom:          custom,
	}
}

// binding is one binding that gives the apply identity a ClusterRole.
type binding struct {
	name    string
	role    string // the ClusterRole it binds; "" when the grants do not want this binding
	cluster bool   // a ClusterRoleBinding; otherwise a RoleBinding in the environment namespace
}

// bindings lists every binding the manager may make for ns, each with the role
// g wants it bound to. Callers pair them by name, never by position.
func (g Grants) bindings(ns string) []binding {
	role := func(on bool, name string) string {
		if on {
			return name
		}
		return ""
	}
	return []binding{
		{nsSABinding, role(g.ServiceAccounts, SAClusterRole), false},
		{nsRBACBinding, role(g.Roles, RBACClusterRole), false},
		{nsCeilingBinding, role((g.Roles || g.Custom) && g.Ceiling != "", g.Ceiling), false},
		{ns + "-rbac-writer", role(g.Cluster, RBACWriterClusterRole), true},
		{ns + "-ceiling", role(g.Cluster && g.Ceiling != "", g.Ceiling), true},
	}
}

// blank is an empty object of b's kind, for reading and deleting.
func (b binding) blank(ns string) client.Object {
	if b.cluster {
		return &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: b.name}}
	}
	return &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: b.name, Namespace: ns}}
}

// object is the binding to apply: the namespace's apply ServiceAccount bound to b.role.
func (b binding) object(env *v1.Environment, ns string) client.Object {
	labels := map[string]string{LabelEnvUID: string(env.UID), "app.kubernetes.io/managed-by": "stackyard"}
	ref := rbacv1.RoleRef{APIGroup: rbacGroup, Kind: "ClusterRole", Name: b.role}
	subjects := []rbacv1.Subject{{Kind: "ServiceAccount", Name: ApplyServiceAccount, Namespace: ns}}
	if b.cluster {
		return &rbacv1.ClusterRoleBinding{
			TypeMeta:   metav1.TypeMeta{APIVersion: rbacGroup + "/v1", Kind: "ClusterRoleBinding"},
			ObjectMeta: metav1.ObjectMeta{Name: b.name, Labels: labels}, RoleRef: ref, Subjects: subjects,
		}
	}
	return &rbacv1.RoleBinding{
		TypeMeta:   metav1.TypeMeta{APIVersion: rbacGroup + "/v1", Kind: "RoleBinding"},
		ObjectMeta: metav1.ObjectMeta{Name: b.name, Namespace: ns, Labels: labels}, RoleRef: ref, Subjects: subjects,
	}
}

// chartKinds is every kind a ChartPolicy governs: its API group and whether it is cluster-scoped.
var chartKinds = map[v1.ChartKind]struct {
	group   string
	cluster bool
}{
	v1.ChartKindServiceAccount:     {"", false},
	v1.ChartKindRole:               {rbacGroup, false},
	v1.ChartKindRoleBinding:        {rbacGroup, false},
	v1.ChartKindClusterRole:        {rbacGroup, true},
	v1.ChartKindClusterRoleBinding: {rbacGroup, true},
}

// IsClusterScoped reports whether the object is one of the cluster-scoped
// kinds a ChartPolicy can allow.
func IsClusterScoped(group, kind string) bool {
	k, ok := chartKinds[v1.ChartKind(kind)]
	return ok && k.cluster && k.group == group
}

// RBACKind returns the kind of ref if it is one a ChartPolicy governs.
func RBACKind(ref v1.InventoryRef) (v1.ChartKind, bool) {
	k, ok := chartKinds[v1.ChartKind(ref.Kind)]
	return v1.ChartKind(ref.Kind), ok && k.group == ref.Group
}

// ObjectError is an apply failure for one rendered object.
type ObjectError struct {
	Kind, Group, Name string
	Err               error
}

func (e *ObjectError) Error() string { return fmt.Sprintf("apply %s %q: %v", e.Kind, e.Name, e.Err) }
func (e *ObjectError) Unwrap() error { return e.Err }

// reader is the uncached reader; cluster-wide RBAC must never be cached.
func (a *Applier) reader() (client.Reader, error) {
	if a.Reader == nil {
		return nil, errors.New("apply: Applier.Reader is required")
	}
	return a.Reader, nil
}

// EnsureGrants converges the environment's grant bindings on g: it applies
// the ones g needs (replacing one whose roleRef changed, as roleRef is
// immutable) and deletes the others, so narrowing or removing a policy leaves
// nothing behind. They are written by the manager, whose bind rights are
// confined to the stackyard roles and ceilings by config/policy/rbac-vap.yaml.
// A binding with one of these names that does not carry the environment's
// label belongs to someone else and is never deleted or overwritten.
func (a *Applier) EnsureGrants(ctx context.Context, env *v1.Environment, ns string, g Grants) (err error) {
	rd, err := a.reader()
	if err != nil {
		return err
	}
	defer func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if err != nil {
			delete(a.grants, env.UID) // unknown: the next pass checks everything
			return
		}
		if a.grants == nil {
			a.grants = map[types.UID]cachedGrants{}
		}
		a.grants[env.UID] = cachedGrants{key: client.ObjectKeyFromObject(env), g: g}
	}()
	// Only what the last converge made can need deleting or has a changed
	// roleRef; after a restart (nothing remembered) everything is checked once.
	a.mu.Lock()
	prev, known := a.grants[env.UID]
	a.mu.Unlock()
	prevRole := map[string]string{}
	if known {
		for _, b := range prev.g.bindings(ns) {
			prevRole[b.name] = b.role
		}
	}
	var errs []error
	for _, b := range g.bindings(ns) {
		want := b.object(env, ns)
		fail := func(err error) { errs = append(errs, fmt.Errorf("%T %q: %w", want, b.name, err)) }
		if role, ok := prevRole[b.name]; ok && role == b.role {
			if b.role != "" {
				if aerr := a.apply(ctx, a.Client, want); aerr != nil { // converge drift cheaply
					fail(aerr)
				}
			}
			continue
		}
		// Read before writing or deleting: a Get needs no rights the delete
		// would (the manager has no delete on ClusterRoleBindings without the ChartPolicy role).
		cur := b.blank(ns)
		gerr := rd.Get(ctx, client.ObjectKeyFromObject(cur), cur)
		switch {
		case apierrors.IsNotFound(gerr):
			cur = nil
		case gerr != nil:
			fail(gerr)
			continue
		case cur.GetLabels()[LabelEnvUID] != string(env.UID):
			fail(ErrClusterObjectConflict)
			continue
		}
		if cur != nil && (b.role == "" || bindingRole(cur) != b.role) {
			if derr := a.Client.Delete(ctx, cur, client.Preconditions{UID: ptrUID(cur)}); client.IgnoreNotFound(derr) != nil {
				fail(derr)
				continue
			}
		}
		if b.role != "" {
			if aerr := a.apply(ctx, a.Client, want); aerr != nil {
				fail(aerr)
			}
		}
	}
	return errors.Join(errs...)
}

// RevokeClusterGrants deletes the environment's cluster-scoped grant bindings
// (those carrying its label). EnsureGrants does this too, but only while the
// workload namespace exists; these outlive a namespace that is gone or terminating.
func (a *Applier) RevokeClusterGrants(ctx context.Context, env *v1.Environment, ns string) error {
	rd, err := a.reader()
	if err != nil {
		return err
	}
	var errs []error
	for _, b := range (Grants{}).bindings(ns) {
		if !b.cluster {
			continue
		}
		cur := b.blank(ns)
		switch gerr := rd.Get(ctx, client.ObjectKeyFromObject(cur), cur); {
		case apierrors.IsNotFound(gerr):
		case gerr != nil:
			errs = append(errs, fmt.Errorf("%T %q: %w", cur, b.name, gerr))
		case cur.GetLabels()[LabelEnvUID] != string(env.UID): // not ours
		default:
			if derr := a.Client.Delete(ctx, cur, client.Preconditions{UID: ptrUID(cur)}); client.IgnoreNotFound(derr) != nil {
				errs = append(errs, fmt.Errorf("%T %q: %w", cur, b.name, derr))
			}
		}
	}
	a.mu.Lock()
	delete(a.grants, env.UID) // unknown now: the next converge checks everything
	a.mu.Unlock()
	return errors.Join(errs...)
}

func ptrUID(o client.Object) *types.UID { u := o.GetUID(); return &u }

func bindingRole(o client.Object) string {
	switch b := o.(type) {
	case *rbacv1.RoleBinding:
		return b.RoleRef.Name
	case *rbacv1.ClusterRoleBinding:
		return b.RoleRef.Name
	}
	return ""
}

type cachedGrants struct {
	key types.NamespacedName
	g   Grants
}

// CheckClusterObject refuses a cluster-scoped object that exists and does not
// carry this environment's UID label: it is never taken over.
func (a *Applier) checkClusterObject(ctx context.Context, env *v1.Environment, o *unstructured.Unstructured) error {
	rd, err := a.reader()
	if err != nil {
		return err
	}
	cur := &unstructured.Unstructured{}
	cur.SetGroupVersionKind(o.GroupVersionKind())
	switch err := rd.Get(ctx, client.ObjectKey{Name: o.GetName()}, cur); {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return nil
	case err != nil:
		return err
	case cur.GetLabels()[LabelEnvUID] != string(env.UID):
		return fmt.Errorf("%w: %s %q", ErrClusterObjectConflict, o.GetKind(), o.GetName())
	}
	return nil
}

// RevokeKinds deletes the inventory's RBAC objects of kinds no longer allowed,
// and its custom-kind objects (a custom group, see v1.IsCustomGroup) whose
// group and Kind are not in allowedCustom (so bumping a kind's version deletes nothing). It returns what was
// deleted and the inventory without them. Namespaced ones go through the
// environment's apply identity, so call it before its grants are narrowed;
// cluster-scoped ones are deleted by the manager. Only objects carrying the
// environment's label and UID go.
func (a *Applier) RevokeKinds(ctx context.Context, env *v1.Environment, ns string, inv []v1.InventoryRef, allowed []v1.ChartKind, allowedCustom []schema.GroupKind, bindable []string) (revoked, remaining []v1.InventoryRef, err error) {
	var getErr error
	revoked, remaining, err = a.revokeWhere(ctx, env, ns, inv, func(r v1.InventoryRef) bool {
		if v1.IsCustomGroup(r.Group) {
			return !slices.Contains(allowedCustom, schema.GroupKind{Group: r.Group, Kind: r.Kind})
		}
		kind, isRBAC := RBACKind(r)
		if !isRBAC {
			return false
		}
		if !slices.Contains(allowed, kind) {
			return true
		}
		if kind != v1.ChartKindRoleBinding {
			return false
		}
		// A RoleBinding to a ClusterRole the policy no longer lists as bindable.
		var rb rbacv1.RoleBinding
		if gerr := a.Client.Get(ctx, types.NamespacedName{Namespace: ns, Name: r.Name}, &rb); gerr != nil {
			if !apierrors.IsNotFound(gerr) {
				getErr = errors.Join(getErr, fmt.Errorf("RoleBinding %q: %w", r.Name, gerr))
			}
			return false
		}
		// The chart's own ClusterRoles carry the clusterPrefix and stay bindable.
		return rb.RoleRef.Kind == "ClusterRole" && !strings.HasPrefix(rb.RoleRef.Name, ns+"-") && !slices.Contains(bindable, rb.RoleRef.Name)
	})
	if err != nil {
		return nil, inv, err
	}
	// Report what was revoked even when a lookup failed, so its event is not lost.
	return revoked, remaining, getErr
}

// DropIngresses deletes the inventory's Ingresses, like RevokeKinds: for a
// preview host that changed or was switched off, before the re-render.
func (a *Applier) DropIngresses(ctx context.Context, env *v1.Environment, ns string, inv []v1.InventoryRef) (dropped, remaining []v1.InventoryRef, err error) {
	return a.revokeWhere(ctx, env, ns, inv, IsIngress)
}

// IsIngress reports whether ref is a networking.k8s.io Ingress.
func IsIngress(ref v1.InventoryRef) bool {
	return ref.Group == "networking.k8s.io" && ref.Kind == "Ingress"
}

func (a *Applier) revokeWhere(ctx context.Context, env *v1.Environment, ns string, inv []v1.InventoryRef, drop func(v1.InventoryRef) bool) (revoked, remaining []v1.InventoryRef, err error) {
	var errs []error
	for _, r := range inv {
		if !drop(r) {
			remaining = append(remaining, r)
			continue
		}
		c, pns := a.Client, ""
		if !IsClusterScoped(r.Group, r.Kind) {
			var cerr error
			if c, cerr = a.ImpersonatedClient(env, ns); cerr != nil {
				return nil, inv, cerr
			}
			pns = ns
		}
		if perr := prune(ctx, c, env, pns, r); perr != nil {
			errs = append(errs, fmt.Errorf("%s %q: %w", r.Kind, r.Name, perr))
			remaining = append(remaining, r)
			continue
		}
		revoked = append(revoked, r)
	}
	if len(errs) > 0 {
		return nil, inv, errors.Join(errs...)
	}
	return revoked, remaining, nil
}

// DeleteClusterObjects removes everything cluster-scoped an environment owns:
// the inventory's cluster-scoped objects and, as a safety sweep (which also
// finds the two grant bindings), every ClusterRole and ClusterRoleBinding
// carrying the environment's UID label. Namespace deletion does not remove any
// of it. The manager deletes them, not the apply identity, so a policy that no
// longer grants the writer role cannot strand them.
func (a *Applier) DeleteClusterObjects(ctx context.Context, env *v1.Environment, inv []v1.InventoryRef) error {
	rd, err := a.reader()
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range inv {
		if IsClusterScoped(r.Group, r.Kind) {
			errs = append(errs, prune(ctx, a.Client, env, "", r))
		}
	}
	sel := client.MatchingLabels{LabelEnvUID: string(env.UID)}
	var roles rbacv1.ClusterRoleList
	var bindings rbacv1.ClusterRoleBindingList
	errs = append(errs, rd.List(ctx, &roles, sel), rd.List(ctx, &bindings, sel))
	del := func(o runtime.Object) error {
		co := o.(client.Object)
		uid := co.GetUID()
		if err := a.Client.Delete(ctx, co, client.Preconditions{UID: &uid}); !apierrors.IsNotFound(err) {
			errs = append(errs, err)
		}
		return nil
	}
	errs = append(errs, meta.EachListItem(&roles, del), meta.EachListItem(&bindings, del))
	a.mu.Lock()
	delete(a.grants, env.UID) // the environment is going away
	a.mu.Unlock()
	return errors.Join(errs...)
}
