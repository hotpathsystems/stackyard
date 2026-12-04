package apply

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

// A grant binding with one of the manager's names that someone else made is
// never deleted or overwritten: the converge reports a conflict instead.
func TestEnsureGrantsRefusesForeignBindings(t *testing.T) {
	needEnv(t)
	a, env := newApplier(), testEnv()
	ns, err := a.EnsureNamespace(t.Context(), env, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	ref := rbacv1.RoleRef{APIGroup: rbacGroup, Kind: "ClusterRole", Name: "stackyard-ceiling-x"}
	foreignRB := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: nsSABinding, Namespace: ns}, RoleRef: ref}
	foreignCRB := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: ns + "-ceiling", Labels: map[string]string{LabelEnvUID: "someone-else"}}, RoleRef: ref}
	for _, o := range []client.Object{foreignRB, foreignCRB} {
		if err := k8s.Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
	// Wanted (the namespaced one is bound to another role, so it would be replaced) and unwanted (would be deleted).
	for name, g := range map[string]Grants{
		"wanted":   {Ceiling: "stackyard-ceiling-y", ServiceAccounts: true, Cluster: true},
		"unwanted": {},
	} {
		err := a.EnsureGrants(t.Context(), env, ns, g)
		if !errors.Is(err, ErrClusterObjectConflict) {
			t.Errorf("%s: err = %v, want ErrClusterObjectConflict", name, err)
		}
		for _, want := range []string{`RoleBinding "` + nsSABinding + `"`, `ClusterRoleBinding "` + ns + `-ceiling"`} {
			if g.ServiceAccounts && !contains(err, want) {
				t.Errorf("%s: err = %v, want it to name %s", name, err, want)
			}
		}
		for _, o := range []client.Object{foreignRB, foreignCRB} {
			cur := o.DeepCopyObject().(client.Object)
			if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(o), cur); err != nil {
				t.Errorf("%s: %T %s was deleted: %v", name, o, o.GetName(), err)
			} else if bindingRole(cur) != "stackyard-ceiling-x" || cur.GetLabels()[LabelEnvUID] == string(env.UID) {
				t.Errorf("%s: %T %s was overwritten", name, o, o.GetName())
			}
		}
	}
}

func contains(err error, s string) bool { return err != nil && strings.Contains(err.Error(), s) }

// stub is a Reader answering every Get with err (or NotFound when nil).
type stub struct {
	client.Reader
	err error
}

func (s stub) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	if s.err != nil {
		return s.err
	}
	return apierrors.NewNotFound(schema.GroupResource{}, "x")
}

// A cluster-scoped object the manager cannot check is not applied: an
// unreadable object is treated as taken, never as free.
func TestCheckClusterObject(t *testing.T) {
	env := testEnv()
	noMatch := &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: rbacGroup, Kind: "ClusterRole"}}
	for _, tc := range []struct {
		name    string
		err     error
		wantErr bool
	}{
		{"free", nil, false},
		{"kind not served", noMatch, false},
		{"server error", apierrors.NewInternalError(errors.New("etcd timeout")), true},
		{"forbidden", apierrors.NewForbidden(schema.GroupResource{Resource: "clusterroles"}, "x", errors.New("no")), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Applier{Reader: stub{err: tc.err}}
			err := a.checkClusterObject(t.Context(), env, unstructuredRole("sy-x-web"))
			if (err != nil) != tc.wantErr || errors.Is(err, ErrClusterObjectConflict) {
				t.Errorf("err = %v, want error: %v (and not a conflict)", err, tc.wantErr)
			}
		})
	}
	t.Run("Apply stops before applying", func(t *testing.T) {
		needEnv(t)
		a := newApplier()
		env := testEnv()
		ns, err := a.EnsureNamespace(t.Context(), env, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		a.Reader = stub{err: apierrors.NewInternalError(errors.New("etcd timeout"))}
		name := ns + "-web"
		_, err = a.Apply(t.Context(), env, ns, []*unstructured.Unstructured{unstructuredRole(name)}, nil)
		var oe *ObjectError
		if !errors.As(err, &oe) || oe.Name != name {
			t.Fatalf("err = %v, want an ObjectError naming %s", err, name)
		}
		if exists(t, types.NamespacedName{Name: name}, &rbacv1.ClusterRole{}) {
			t.Error("the ClusterRole was applied although it could not be checked")
		}
	})
}

type failDelete struct{ client.Client }

func (failDelete) Delete(context.Context, client.Object, ...client.DeleteOption) error {
	return errors.New("delete refused")
}

func TestRevokeKindsKeepsWhatItCannotOrMustNotDelete(t *testing.T) {
	needEnv(t)
	a, env := newApplier(), testEnv()
	ns, err := a.EnsureNamespace(t.Context(), env, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	foreignUID := clusterRole(ns+"-foreign-uid", map[string]string{LabelEnvUID: "someone-else"})
	mine := clusterRole(ns+"-mine", map[string]string{LabelEnvUID: string(env.UID)})
	for _, o := range []client.Object{foreignUID, mine} {
		if err := k8s.Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
	cr := func(name string) v1.InventoryRef {
		return v1.InventoryRef{Group: rbacGroup, Version: "v1", Kind: "ClusterRole", Name: name}
	}
	// An inventory entry naming another environment's object is a no-op: the object stays.
	if _, _, err := a.RevokeKinds(t.Context(), env, ns, []v1.InventoryRef{cr(foreignUID.Name)}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !exists(t, client.ObjectKeyFromObject(foreignUID), foreignUID) {
		t.Error("an object labelled for another environment's UID was deleted")
	}
	// A delete that fails keeps the object in the inventory, so the next pass retries.
	a.Client = failDelete{k8s}
	inv := []v1.InventoryRef{cr(mine.Name)}
	revoked, remaining, err := a.RevokeKinds(t.Context(), env, ns, inv, nil, nil, nil)
	if err == nil || len(revoked) != 0 || len(remaining) != 1 || remaining[0].Name != mine.Name {
		t.Errorf("revoked = %v, remaining = %v, err = %v; want it kept and the error returned", revoked, remaining, err)
	}
	if !exists(t, client.ObjectKeyFromObject(mine), mine) {
		t.Error("the object must still exist after a failed delete")
	}
}

func TestBindingRole(t *testing.T) {
	for _, tc := range []struct {
		o    client.Object
		want string
	}{
		{&rbacv1.RoleBinding{RoleRef: rbacv1.RoleRef{Name: "a"}}, "a"},
		{&rbacv1.ClusterRoleBinding{RoleRef: rbacv1.RoleRef{Name: "b"}}, "b"},
		{&rbacv1.ClusterRole{}, ""},
	} {
		if got := bindingRole(tc.o); got != tc.want {
			t.Errorf("bindingRole(%T) = %q, want %q", tc.o, got, tc.want)
		}
	}
}

// ObjectError names the object, keeps the cause reachable, and is what the
// controller turns into ApplyForbidden.
func TestObjectError(t *testing.T) {
	cause := apierrors.NewForbidden(schema.GroupResource{Resource: "roles"}, "web", errors.New("escalation"))
	var err error = &ObjectError{Kind: "Role", Group: rbacGroup, Name: "web", Err: cause}
	if got, want := err.Error(), fmt.Sprintf("apply Role %q: %v", "web", cause); got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
	wrapped := fmt.Errorf("apply: %w", err)
	var oe *ObjectError
	if !errors.As(wrapped, &oe) || oe.Name != "web" {
		t.Errorf("errors.As through a wrap failed: %v", wrapped)
	}
	if !apierrors.IsForbidden(wrapped) {
		t.Error("the cause must stay reachable through Unwrap")
	}
}

func TestInstallRankKeepsRolesBeforeBindings(t *testing.T) {
	order := []string{"ServiceAccount", "ClusterRole", "ClusterRoleBinding", "Role", "RoleBinding", "Deployment"}
	for i := 1; i < len(order); i++ {
		if installRank(order[i-1]) >= installRank(order[i]) {
			t.Errorf("%s must install before %s", order[i-1], order[i])
		}
	}
	if installRank("Unknown") <= installRank("CronJob") {
		t.Error("unknown kinds go last")
	}
}
