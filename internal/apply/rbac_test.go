package apply

import (
	"context"
	"errors"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

func TestGrantsFor(t *testing.T) {
	tests := []struct {
		name   string
		kinds  []v1.ChartKind
		custom bool
		want   Grants
	}{
		{"none", nil, false, Grants{Ceiling: "c"}},
		{"serviceaccount only", []v1.ChartKind{"ServiceAccount"}, false, Grants{Ceiling: "c", ServiceAccounts: true}},
		{"role", []v1.ChartKind{"Role"}, false, Grants{Ceiling: "c", Roles: true}},
		{"rolebinding", []v1.ChartKind{"RoleBinding"}, false, Grants{Ceiling: "c", Roles: true}},
		{"clusterrole", []v1.ChartKind{"ClusterRole"}, false, Grants{Ceiling: "c", Cluster: true}},
		{"clusterrolebinding with serviceaccount", []v1.ChartKind{"ClusterRoleBinding", "ServiceAccount"}, false, Grants{Ceiling: "c", ServiceAccounts: true, Cluster: true}},
		{"custom alone", nil, true, Grants{Ceiling: "c", Custom: true}},
		{"custom with role", []v1.ChartKind{"Role"}, true, Grants{Ceiling: "c", Roles: true, Custom: true}},
		{"all", []v1.ChartKind{"ServiceAccount", "Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding"}, false, Grants{Ceiling: "c", ServiceAccounts: true, Roles: true, Cluster: true}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := GrantsFor(tc.kinds, tc.custom, "c"); got != tc.want {
				t.Errorf("GrantsFor = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Custom alone binds only the namespaced ceiling: no writer role, nothing cluster-wide, and nothing without a ceiling.
func TestCustomBindings(t *testing.T) {
	for _, tc := range []struct{ ceiling, want string }{{"c", "c"}, {"", ""}} {
		for _, b := range (Grants{Custom: true, Ceiling: tc.ceiling}).bindings("sy-x") {
			want := ""
			if b.name == nsCeilingBinding {
				want = tc.want
			}
			if b.role != want {
				t.Errorf("ceiling %q: binding %s has role %q, want %q", tc.ceiling, b.name, b.role, want)
			}
		}
	}
}

// A ServiceAccount-only policy gets no Role or RoleBinding write rights.
func TestServiceAccountPolicyHasNoRoleWrite(t *testing.T) {
	for _, b := range GrantsFor([]v1.ChartKind{"ServiceAccount"}, false, "").bindings("sy-x") {
		if want := b.name == nsSABinding; (b.role != "") != want {
			t.Errorf("binding %s has role %q, want it wanted only for the ServiceAccount binding", b.name, b.role)
		}
	}
}

// bindings returns which of the environment's five grant bindings exist.
func bindings(t *testing.T, ns string) [5]bool {
	t.Helper()
	return [5]bool{
		exists(t, types.NamespacedName{Namespace: ns, Name: nsSABinding}, &rbacv1.RoleBinding{}),
		exists(t, types.NamespacedName{Namespace: ns, Name: nsRBACBinding}, &rbacv1.RoleBinding{}),
		exists(t, types.NamespacedName{Namespace: ns, Name: nsCeilingBinding}, &rbacv1.RoleBinding{}),
		exists(t, types.NamespacedName{Name: ns + "-rbac-writer"}, &rbacv1.ClusterRoleBinding{}),
		exists(t, types.NamespacedName{Name: ns + "-ceiling"}, &rbacv1.ClusterRoleBinding{}),
	}
}

func TestEnsureGrantsConvergesBothWays(t *testing.T) {
	needEnv(t)
	a, env := newApplier(), testEnv()
	ns, err := a.EnsureNamespace(t.Context(), env, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	const c = "stackyard-ceiling-x"
	all := Grants{Ceiling: c, ServiceAccounts: true, Roles: true, Cluster: true}
	steps := []struct {
		name string
		g    Grants
		want [5]bool
	}{
		{"nothing", Grants{}, [5]bool{}},
		{"everything", all, [5]bool{true, true, true, true, true}},
		{"idempotent", all, [5]bool{true, true, true, true, true}},
		{"roles only", Grants{Ceiling: c, Roles: true}, [5]bool{false, true, true, false, false}},
		{"serviceaccount only", Grants{ServiceAccounts: true}, [5]bool{true, false, false, false, false}},
		{"cluster only", Grants{Ceiling: c, Cluster: true}, [5]bool{false, false, false, true, true}},
		{"custom only", Grants{Ceiling: c, Custom: true}, [5]bool{false, false, true, false, false}},
		{"revoked", Grants{}, [5]bool{}},
	}
	for _, s := range steps {
		if err := a.EnsureGrants(t.Context(), env, ns, s.g); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		if got := bindings(t, ns); got != s.want {
			t.Fatalf("%s: bindings (sa, rbac, ceiling, writer, cluster-ceiling) = %v, want %v", s.name, got, s.want)
		}
	}

	// A fresh manager remembers nothing and must still revoke what an earlier one made.
	if err := a.EnsureGrants(t.Context(), env, ns, all); err != nil {
		t.Fatal(err)
	}
	if err := newApplier().EnsureGrants(t.Context(), env, ns, Grants{}); err != nil {
		t.Fatal(err)
	}
	if got := bindings(t, ns); got != [5]bool{} {
		t.Errorf("after a restart, bindings = %v, want all revoked", got)
	}

	if err := a.EnsureGrants(t.Context(), env, ns, all); err != nil {
		t.Fatal(err)
	}
	var crb rbacv1.ClusterRoleBinding
	if err := k8s.Get(t.Context(), types.NamespacedName{Name: ns + "-ceiling"}, &crb); err != nil {
		t.Fatal(err)
	}
	if crb.RoleRef.Name != c || crb.Labels[LabelEnvUID] != string(env.UID) ||
		!reflect.DeepEqual(crb.Subjects, []rbacv1.Subject{{Kind: "ServiceAccount", Name: ApplyServiceAccount, Namespace: ns}}) {
		t.Errorf("ceiling binding = %+v", crb)
	}
}

// roleRef is immutable: a changed ceiling must replace the bindings, not fail.
func TestEnsureGrantsReplacesChangedCeiling(t *testing.T) {
	needEnv(t)
	a, env := newApplier(), testEnv()
	ns, err := a.EnsureNamespace(t.Context(), env, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, ceiling := range []string{"stackyard-ceiling-a", "stackyard-ceiling-b", "stackyard-ceiling-a"} {
		// A fresh Applier too, as after a restart: it has to notice the old roleRef by reading it.
		for _, ap := range []*Applier{a, newApplier()} {
			if err := ap.EnsureGrants(t.Context(), env, ns, Grants{Ceiling: ceiling, Roles: true, Cluster: true}); err != nil {
				t.Fatalf("ceiling %s: %v", ceiling, err)
			}
			var rb rbacv1.RoleBinding
			var crb rbacv1.ClusterRoleBinding
			if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: nsCeilingBinding}, &rb); err != nil {
				t.Fatal(err)
			}
			if err := k8s.Get(t.Context(), types.NamespacedName{Name: ns + "-ceiling"}, &crb); err != nil {
				t.Fatal(err)
			}
			if rb.RoleRef.Name != ceiling || crb.RoleRef.Name != ceiling {
				t.Fatalf("roleRefs = %s, %s; want %s", rb.RoleRef.Name, crb.RoleRef.Name, ceiling)
			}
		}
	}
}

// A failed converge must not leave a remembered state that skips the next check.
func TestEnsureGrantsErrorForgetsTheCache(t *testing.T) {
	s := scheme0(t)
	_ = rbacv1.AddToScheme(s)
	boom := errors.New("apiserver down")
	rd := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return boom
		},
	}).Build()
	env := testEnv()
	a := &Applier{Client: rd, Reader: rd, Scheme: s}
	a.grants = map[types.UID]cachedGrants{env.UID: {g: Grants{}}}
	// A change from the remembered state forces a read, which fails.
	if err := a.EnsureGrants(t.Context(), env, "ns", Grants{Ceiling: "c", Roles: true}); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the read failure", err)
	}
	if _, ok := a.grants[env.UID]; ok {
		t.Error("the cache entry must be dropped after an error")
	}
	// Forget drops the entry too.
	a.grants[env.UID] = cachedGrants{key: client.ObjectKeyFromObject(env)}
	a.Forget(client.ObjectKeyFromObject(env))
	if len(a.grants) != 0 {
		t.Error("Forget must drop the grants entry")
	}
}

func TestReaderIsRequired(t *testing.T) {
	a := &Applier{Client: fake.NewClientBuilder().Build()}
	env := testEnv()
	if err := a.EnsureGrants(t.Context(), env, "ns", Grants{}); err == nil {
		t.Error("EnsureGrants without a Reader must fail, not fall back to the cached client")
	}
	if err := a.DeleteClusterObjects(t.Context(), env, nil); err == nil {
		t.Error("DeleteClusterObjects without a Reader must fail")
	}
}

func clusterRole(name string, labels map[string]string) *rbacv1.ClusterRole {
	return &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
}

// Teardown removes the inventory's cluster-scoped objects and everything else
// carrying the environment's label (both grant bindings included), and nothing
// that is not its own.
func TestDeleteClusterObjects(t *testing.T) {
	needEnv(t)
	a, env := newApplier(), testEnv()
	ns, err := a.EnsureNamespace(t.Context(), env, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.EnsureGrants(t.Context(), env, ns, Grants{Ceiling: "stackyard-ceiling-x", ServiceAccounts: true, Cluster: true}); err != nil {
		t.Fatal(err)
	}
	mine := map[string]string{LabelEnvUID: string(env.UID)}
	inventoried := clusterRole(ns+"-inventoried", mine)
	stray := clusterRole(ns+"-stray", mine) // not in the inventory: the sweep finds it by label
	strayBinding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: ns + "-stray", Labels: mine},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacGroup, Kind: "ClusterRole", Name: stray.Name}}
	otherEnv := clusterRole(ns+"-other-env", map[string]string{LabelEnvUID: "someone-else"})
	unlabelled := clusterRole(ns+"-unlabelled", nil)
	for _, o := range []client.Object{inventoried, stray, strayBinding, otherEnv, unlabelled} {
		if err := k8s.Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
	inv := []v1.InventoryRef{
		{Group: rbacGroup, Version: "v1", Kind: "ClusterRole", Name: inventoried.Name},
		{Group: rbacGroup, Version: "v1", Kind: "ClusterRole", Name: otherEnv.Name},   // labelled for another environment
		{Group: rbacGroup, Version: "v1", Kind: "ClusterRole", Name: unlabelled.Name}, // not labelled at all
		{Version: "v1", Kind: "ConfigMap", Name: "ignored"},                           // namespaced: not this function's business
	}
	if err := a.DeleteClusterObjects(t.Context(), env, inv); err != nil {
		t.Fatal(err)
	}
	for _, o := range []client.Object{inventoried, stray, strayBinding} {
		if exists(t, client.ObjectKeyFromObject(o), o) {
			t.Errorf("%T %s must be deleted", o, o.GetName())
		}
	}
	// The namespaced bindings go with the namespace; the cluster-scoped ones must not outlive it.
	if got := bindings(t, ns); got[3] || got[4] {
		t.Errorf("cluster grant bindings left behind: %v", got)
	}
	for _, o := range []client.Object{otherEnv, unlabelled} {
		if !exists(t, client.ObjectKeyFromObject(o), o) {
			t.Errorf("%s is not this environment's and must stay", o.GetName())
		}
	}
	if err := a.DeleteClusterObjects(t.Context(), env, inv); err != nil {
		t.Errorf("second run (idempotent): %v", err)
	}

	// A binding named like ours but labelled for someone else is not ours to delete.
	foreign := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: ns + "-ceiling", Labels: map[string]string{LabelEnvUID: "someone-else"}},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacGroup, Kind: "ClusterRole", Name: "stackyard-ceiling-x"}}
	if err := k8s.Create(t.Context(), foreign); err != nil {
		t.Fatal(err)
	}
	if err := a.DeleteClusterObjects(t.Context(), env, nil); err != nil {
		t.Fatal(err)
	}
	if !exists(t, client.ObjectKeyFromObject(foreign), foreign) {
		t.Error("a ClusterRoleBinding labelled for another environment was deleted")
	}
}

func unstructuredRole(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": rbacGroup + "/v1", "kind": "ClusterRole",
		"metadata": map[string]any{"name": name},
		"rules":    []any{},
	}}
}

// An existing cluster-scoped object of someone else is never taken over.
func TestApplyRefusesToStealClusterObjects(t *testing.T) {
	needEnv(t)
	a, env := newApplier(), testEnv()
	ns, err := a.EnsureNamespace(t.Context(), env, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for name, labels := range map[string]map[string]string{
		"other-env":  {LabelEnvUID: "someone-else"},
		"unlabelled": nil,
	} {
		o := clusterRole(ns+"-"+name, labels)
		if err := k8s.Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
		_, err := a.Apply(t.Context(), env, ns, []*unstructured.Unstructured{unstructuredRole(o.Name)}, nil)
		if !errors.Is(err, ErrClusterObjectConflict) {
			t.Errorf("%s: err = %v, want ErrClusterObjectConflict", name, err)
		}
		var got rbacv1.ClusterRole
		if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(o), &got); err != nil || got.Labels[LabelEnvUID] == string(env.UID) {
			t.Errorf("%s: the object was taken over: %v %v", name, got.Labels, err)
		}
	}
}

// RevokeKinds deletes only applied RBAC objects of kinds that are no longer
// allowed, and only those carrying the environment's label.
func TestRevokeKinds(t *testing.T) {
	needEnv(t)
	a, env := newApplier(), testEnv()
	ns, err := a.EnsureNamespace(t.Context(), env, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	mine := map[string]string{LabelEnvUID: string(env.UID)}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: ns, Labels: mine}}
	foreignSA := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "not-ours", Namespace: ns}}
	role := clusterRole(ns+"-web", mine)
	for _, o := range []client.Object{sa, foreignSA, role} {
		if err := k8s.Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
	// The apply identity deletes the namespaced ServiceAccount: give it the right to.
	if err := a.EnsureGrants(t.Context(), env, ns, Grants{ServiceAccounts: true}); err != nil {
		t.Fatal(err)
	}
	inv := []v1.InventoryRef{
		{Version: "v1", Kind: "ConfigMap", Name: "cm"},
		{Version: "v1", Kind: "ServiceAccount", Name: "web"},
		{Version: "v1", Kind: "ServiceAccount", Name: "not-ours"},
		{Group: rbacGroup, Version: "v1", Kind: "ClusterRole", Name: role.Name},
	}
	var revoked, rest []v1.InventoryRef
	err = retryRBAC(t, func() error {
		var err error
		revoked, rest, err = a.RevokeKinds(t.Context(), env, ns, inv, []v1.ChartKind{"Role"}, nil, nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(revoked); got != 3 {
		t.Errorf("revoked %+v, want the two ServiceAccounts and the ClusterRole (a foreign one is a no-op delete)", revoked)
	}
	if len(rest) != 1 || rest[0].Kind != "ConfigMap" {
		t.Errorf("remaining = %+v, want only the ConfigMap", rest)
	}
	if exists(t, client.ObjectKeyFromObject(sa), sa) || exists(t, client.ObjectKeyFromObject(role), role) {
		t.Error("labelled objects of a revoked kind must be deleted")
	}
	if !exists(t, client.ObjectKeyFromObject(foreignSA), foreignSA) {
		t.Error("an object without the environment's label must stay")
	}
	// Allowed kinds stay.
	revoked, _, err = a.RevokeKinds(t.Context(), env, ns, inv, []v1.ChartKind{"ServiceAccount", "ClusterRole"}, nil, nil)
	if err != nil || len(revoked) != 0 {
		t.Errorf("nothing is revoked while the kinds are allowed: %+v, %v", revoked, err)
	}
}

// A chart RoleBinding to a ClusterRole the policy stopped listing as bindable
// is revoked; one to a listed ClusterRole or to a namespaced Role stays.
func TestRevokeKindsBindable(t *testing.T) {
	needEnv(t)
	a, env := newApplier(), testEnv()
	ns, err := a.EnsureNamespace(t.Context(), env, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.EnsureGrants(t.Context(), env, ns, Grants{Ceiling: "stackyard-ceiling-x", Roles: true}); err != nil {
		t.Fatal(err)
	}
	mine := map[string]string{LabelEnvUID: string(env.UID)}
	rb := func(name, kind, role string) *rbacv1.RoleBinding {
		return &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: mine},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacGroup, Kind: kind, Name: role},
			Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "web", Namespace: ns}},
		}
	}
	dropped, kept, local := rb("dropped", "ClusterRole", "gone-role"), rb("kept", "ClusterRole", "agones-sdk"), rb("local", "Role", "gone-role")
	own := rb("own", "ClusterRole", ns+"-reader") // the chart's own prefixed ClusterRole
	var inv []v1.InventoryRef
	for _, o := range []*rbacv1.RoleBinding{dropped, kept, local, own} {
		if err := k8s.Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
		inv = append(inv, v1.InventoryRef{Group: rbacGroup, Version: "v1", Kind: "RoleBinding", Name: o.Name})
	}
	var revoked []v1.InventoryRef
	err = retryRBAC(t, func() error {
		var err error
		revoked, _, err = a.RevokeKinds(t.Context(), env, ns, inv, []v1.ChartKind{"RoleBinding"}, nil, []string{"agones-sdk"})
		return err
	})
	if err != nil || len(revoked) != 1 || revoked[0].Name != "dropped" {
		t.Fatalf("revoked = %+v, %v; want only the binding to gone-role", revoked, err)
	}
	if exists(t, client.ObjectKeyFromObject(dropped), dropped) || !exists(t, client.ObjectKeyFromObject(kept), kept) || !exists(t, client.ObjectKeyFromObject(local), local) ||
		!exists(t, client.ObjectKeyFromObject(own), own) {
		t.Error("only the RoleBinding to the no-longer-bindable ClusterRole may be deleted")
	}
}

// Custom refs go unless their group and Kind are allowed (any version); every
// other ref is judged by the built-in rules. No CRD is installed, so deleting a
// custom ref is a no-op the apply identity reports as revoked.
func TestRevokeKindsCustom(t *testing.T) {
	needEnv(t)
	a, env := newApplier(), testEnv()
	ns, err := a.EnsureNamespace(t.Context(), env, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	ref := func(g, v, k string) v1.InventoryRef { return v1.InventoryRef{Group: g, Version: v, Kind: k, Name: "x"} }
	es, ir := ref("external-secrets.io", "v1", "ExternalSecret"), ref("traefik.io", "v1alpha1", "IngressRoute")
	keep := []v1.InventoryRef{ref("apps", "v1", "Deployment"), ref("networking.k8s.io", "v1", "Ingress"), ref(rbacGroup, "v1", "Role")}
	inv := append([]v1.InventoryRef{es, ir}, keep...)
	for _, tc := range []struct {
		name    string
		allowed []schema.GroupKind
		revoked []v1.InventoryRef
	}{
		{"none allowed", nil, []v1.InventoryRef{es, ir}},
		{"other version allowed", []schema.GroupKind{{Group: "external-secrets.io", Kind: "ExternalSecret"}}, []v1.InventoryRef{ir}},
		{"all allowed", []schema.GroupKind{{Group: "external-secrets.io", Kind: "ExternalSecret"}, {Group: "traefik.io", Kind: "IngressRoute"}}, nil},
		{"same kind other group", []schema.GroupKind{{Group: "other.io", Kind: "ExternalSecret"}}, []v1.InventoryRef{es, ir}},
	} {
		revoked, rest, err := a.RevokeKinds(t.Context(), env, ns, inv, []v1.ChartKind{"Role"}, tc.allowed, nil)
		if err != nil || !reflect.DeepEqual(revoked, tc.revoked) {
			t.Errorf("%s: revoked = %v, %v; want %v", tc.name, revoked, err, tc.revoked)
		}
		if len(rest) != len(inv)-len(tc.revoked) {
			t.Errorf("%s: remaining = %v", tc.name, rest)
		}
	}
}
