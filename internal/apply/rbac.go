package apply

import (
	"context"
	"errors"
	"fmt"
	"slices"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/Jacobbrewer1/stackyard/api/v1alpha1"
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
}

// GrantsFor derives Grants from the kinds a policy allows (v1.ChartKind names).
func GrantsFor(kinds []string, ceiling string) Grants {
	has := func(k ...v1.ChartKind) bool {
		return slices.ContainsFunc(k, func(c v1.ChartKind) bool { return slices.Contains(kinds, string(c)) })
	}
	return Grants{
		Ceiling:         ceiling,
		ServiceAccounts: has(v1.ChartKindServiceAccount),
		Roles:           has(v1.ChartKindRole, v1.ChartKindRoleBinding),
		Cluster:         has(v1.ChartKindClusterRole, v1.ChartKindClusterRoleBinding),
	}
}

// wanted lists, in EnsureGrants order, which of the five bindings g needs.
func (g Grants) wanted() [5]bool {
	return [5]bool{g.ServiceAccounts, g.Roles, g.Roles && g.Ceiling != "", g.Cluster, g.Cluster && g.Ceiling != ""}
}

// IsClusterScoped reports whether the object is one of the cluster-scoped
// kinds a ChartPolicy can allow.
func IsClusterScoped(group, kind string) bool {
	return group == rbacGroup && (kind == "ClusterRole" || kind == "ClusterRoleBinding")
}

// RBACKind returns the v1.ChartKind name of ref if it is a kind a ChartPolicy governs.
func RBACKind(ref v1.InventoryRef) (string, bool) {
	switch {
	case ref.Group == "" && ref.Kind == "ServiceAccount":
		return ref.Kind, true
	case ref.Group == rbacGroup && slices.Contains([]string{"Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding"}, ref.Kind):
		return ref.Kind, true
	}
	return "", false
}

// ObjectError is an apply failure for one rendered object.
type ObjectError struct {
	Kind, Group, Name string
	Err               error
}

func (e *ObjectError) Error() string { return fmt.Sprintf("apply %s %q: %v", e.Kind, e.Name, e.Err) }
func (e *ObjectError) Unwrap() error { return e.Err }

func clusterBindingName(ns, suffix string) string { return ns + "-" + suffix }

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
	subject := []rbacv1.Subject{{Kind: "ServiceAccount", Name: ApplyServiceAccount, Namespace: ns}}
	labels := map[string]string{LabelEnvUID: string(env.UID), "app.kubernetes.io/managed-by": "stackyard"}
	type binding struct {
		obj  client.Object
		role string
	}
	rb := func(name, role string) binding {
		return binding{&rbacv1.RoleBinding{
			TypeMeta:   metav1.TypeMeta{APIVersion: rbacGroup + "/v1", Kind: "RoleBinding"},
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacGroup, Kind: "ClusterRole", Name: role},
			Subjects:   subject,
		}, role}
	}
	crb := func(suffix, role string) binding {
		return binding{&rbacv1.ClusterRoleBinding{
			TypeMeta:   metav1.TypeMeta{APIVersion: rbacGroup + "/v1", Kind: "ClusterRoleBinding"},
			ObjectMeta: metav1.ObjectMeta{Name: clusterBindingName(ns, suffix), Labels: labels},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacGroup, Kind: "ClusterRole", Name: role},
			Subjects:   subject,
		}, role}
	}
	bs := []binding{
		rb(nsSABinding, SAClusterRole), rb(nsRBACBinding, RBACClusterRole), rb(nsCeilingBinding, g.Ceiling),
		crb("rbac-writer", RBACWriterClusterRole), crb("ceiling", g.Ceiling),
	}
	// Only what the last converge made can need deleting or has a changed
	// roleRef; after a restart (nothing remembered) everything is checked once.
	a.mu.Lock()
	prev, known := a.grants[env.UID]
	a.mu.Unlock()
	var errs []error
	for i, want := range g.wanted() {
		b := bs[i]
		if known && prev.g.Ceiling == g.Ceiling && prev.g.wanted()[i] == want {
			if want {
				errs = append(errs, a.apply(ctx, a.Client, b.obj)) // converge drift cheaply
			}
			continue
		}
		// Read before writing or deleting: a Get needs no rights the delete
		// would (the manager has no delete on ClusterRoleBindings without the ChartPolicy role).
		cur, _ := b.obj.DeepCopyObject().(client.Object)
		gerr := rd.Get(ctx, client.ObjectKeyFromObject(b.obj), cur)
		switch {
		case apierrors.IsNotFound(gerr):
			cur = nil
		case gerr != nil:
			errs = append(errs, fmt.Errorf("%T %q: %w", b.obj, b.obj.GetName(), gerr))
			continue
		}
		if cur != nil && (!want || bindingRole(cur) != b.role) {
			if derr := a.Client.Delete(ctx, cur, client.Preconditions{UID: ptrUID(cur)}); client.IgnoreNotFound(derr) != nil {
				errs = append(errs, fmt.Errorf("%T %q: %w", b.obj, b.obj.GetName(), derr))
				continue
			}
		}
		if want {
			if aerr := a.apply(ctx, a.Client, b.obj); aerr != nil {
				errs = append(errs, fmt.Errorf("%T %q: %w", b.obj, b.obj.GetName(), aerr))
			}
		}
	}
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

// RevokeKinds deletes the inventory's RBAC objects of kinds no longer allowed
// (allowed: v1.ChartKind names) and returns what was deleted and the inventory
// without them. Namespaced ones go through the environment's apply identity,
// so call it before its grants are narrowed; cluster-scoped ones are deleted
// by the manager. Only objects carrying the environment's label and UID go.
func (a *Applier) RevokeKinds(ctx context.Context, env *v1.Environment, ns string, inv []v1.InventoryRef, allowed []string) (revoked, remaining []v1.InventoryRef, err error) {
	var errs []error
	for _, r := range inv {
		kind, isRBAC := RBACKind(r)
		if !isRBAC || slices.Contains(allowed, kind) {
			remaining = append(remaining, r)
			continue
		}
		c, pns := client.Client(a.Client), ""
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
	var swept []client.Object
	for i := range roles.Items {
		swept = append(swept, &roles.Items[i])
	}
	for i := range bindings.Items {
		swept = append(swept, &bindings.Items[i])
	}
	for _, o := range swept {
		uid := o.GetUID()
		if err := a.Client.Delete(ctx, o, client.Preconditions{UID: &uid}); !apierrors.IsNotFound(err) {
			errs = append(errs, err)
		}
	}
	a.mu.Lock()
	delete(a.grants, env.UID) // the environment is going away
	a.mu.Unlock()
	return errors.Join(errs...)
}
