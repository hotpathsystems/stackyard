package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/apply"
)

func policyOf(name string, namespaces, systems []string, ceiling string, kinds ...v1.ChartKind) v1.ChartPolicy {
	return v1.ChartPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.ChartPolicySpec{
			Selector:           v1.ChartPolicySelector{Namespaces: namespaces, Systems: systems},
			AllowKinds:         kinds,
			CeilingClusterRole: ceiling,
		},
	}
}

func TestDecideBindableUnion(t *testing.T) {
	a := policyOf("a", []string{"team"}, nil, "stackyard-ceiling-a", "RoleBinding")
	a.Spec.BindableClusterRoles = []string{"agones-sdk", "gs-allocate"}
	b := policyOf("b", []string{"team"}, nil, "stackyard-ceiling-a", "RoleBinding")
	b.Spec.BindableClusterRoles = []string{"agones-sdk", "another"}
	c := policyOf("c", []string{"elsewhere"}, nil, "stackyard-ceiling-a", "RoleBinding")
	c.Spec.BindableClusterRoles = []string{"not-mine"}
	d, err := decide("team", "shop", []v1.ChartPolicy{a, b, c})
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(d.Bindable); got != "[agones-sdk another gs-allocate]" {
		t.Errorf("bindable = %s", got)
	}
}

func TestDecidePodSecurity(t *testing.T) {
	a := policyOf("a", []string{"team"}, nil, "")
	d, err := decide("team", "shop", []v1.ChartPolicy{a})
	if err != nil || d.PodSecurity != "restricted" {
		t.Fatalf("default = %q, %v", d.PodSecurity, err)
	}
	b := policyOf("b", []string{"team"}, nil, "")
	b.Spec.PodSecurity = "baseline"
	c := policyOf("c", []string{"elsewhere"}, nil, "")
	c.Spec.PodSecurity = "baseline"
	if d, _ := decide("team", "shop", []v1.ChartPolicy{a, b}); d.PodSecurity != "baseline" {
		t.Errorf("any baseline = %q", d.PodSecurity)
	}
	if d, _ := decide("team", "shop", []v1.ChartPolicy{a, c}); d.PodSecurity != "restricted" {
		t.Errorf("non-matching baseline = %q", d.PodSecurity)
	}
}

func TestDecide(t *testing.T) {
	tests := []struct {
		name     string
		policies []v1.ChartPolicy
		wantKind []string
		ceiling  string
		conflict bool
	}{
		{"no policies", nil, nil, "", false},
		{"namespace does not match", []v1.ChartPolicy{policyOf("a", []string{"other"}, nil, "", "ServiceAccount")}, nil, "", false},
		{"namespace matches", []v1.ChartPolicy{policyOf("a", []string{"other", "team"}, nil, "stackyard-ceiling-a", "Role")}, []string{"Role"}, "stackyard-ceiling-a", false},
		{"system listed", []v1.ChartPolicy{policyOf("a", []string{"team"}, []string{"shop"}, "stackyard-ceiling-a", "Role")}, []string{"Role"}, "stackyard-ceiling-a", false},
		{"system not listed", []v1.ChartPolicy{policyOf("a", []string{"team"}, []string{"other"}, "stackyard-ceiling-a", "Role")}, nil, "", false},
		{"union of kinds, same ceiling", []v1.ChartPolicy{
			policyOf("a", []string{"team"}, nil, "stackyard-ceiling-a", "Role", "RoleBinding"),
			policyOf("b", []string{"team"}, []string{"shop"}, "stackyard-ceiling-a", "RoleBinding", "ClusterRole"),
		}, []string{"ClusterRole", "Role", "RoleBinding"}, "stackyard-ceiling-a", false},
		{"serviceaccount-only policy has no ceiling to conflict with", []v1.ChartPolicy{
			policyOf("a", []string{"team"}, nil, "", "ServiceAccount"),
			policyOf("b", []string{"team"}, nil, "stackyard-ceiling-b", "Role"),
		}, []string{"Role", "ServiceAccount"}, "stackyard-ceiling-b", false},
		{"a ceiling on a serviceaccount-only policy is ignored", []v1.ChartPolicy{
			policyOf("a", []string{"team"}, nil, "stackyard-ceiling-a", "ServiceAccount"),
			policyOf("b", []string{"team"}, nil, "stackyard-ceiling-b", "Role"),
		}, []string{"Role", "ServiceAccount"}, "stackyard-ceiling-b", false},
		{"different ceilings conflict", []v1.ChartPolicy{
			policyOf("a", []string{"team"}, nil, "stackyard-ceiling-a", "Role"),
			policyOf("b", []string{"team"}, nil, "stackyard-ceiling-b", "Role"),
		}, nil, "", true},
		{"different ceilings on non-matching policies do not conflict", []v1.ChartPolicy{
			policyOf("a", []string{"team"}, nil, "stackyard-ceiling-a", "Role"),
			policyOf("b", []string{"elsewhere"}, nil, "stackyard-ceiling-b", "Role"),
		}, []string{"Role"}, "stackyard-ceiling-a", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, err := decide("team", "shop", tc.policies)
			if tc.conflict {
				if !errors.Is(err, errPolicyConflict) || !strings.Contains(err.Error(), "stackyard-ceiling-a (a)") || !strings.Contains(err.Error(), "stackyard-ceiling-b (b)") {
					t.Fatalf("err = %v, want a conflict naming both ceilings and policies", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(d.Kinds) != fmt.Sprint(tc.wantKind) || d.Ceiling != tc.ceiling {
				t.Errorf("decision = %+v, want kinds %v ceiling %q", d, tc.wantKind, tc.ceiling)
			}
		})
	}
}

// ---- envtest ----

var (
	rbacOnce  sync.Once
	rbacErr   error
	commitSeq atomic.Int64
)

// rbacSetup installs, once, what a cluster running ChartPolicy has: the two
// env-rbac ClusterRoles, the RBAC admission policies, and two ceilings.
func rbacSetup(t *testing.T) {
	t.Helper()
	needEnv(t)
	rbacOnce.Do(func() {
		ctx := t.Context()
		split := func(rel string) [][]byte {
			raw, err := os.ReadFile(filepath.Join("..", "..", rel))
			if err != nil {
				rbacErr = err
				return nil
			}
			var docs [][]byte
			for _, d := range strings.Split(string(raw), "\n---\n") {
				docs = append(docs, []byte(d))
			}
			return docs
		}
		for _, d := range split("config/rbac/env-rbac-clusterroles.yaml") {
			var r rbacv1.ClusterRole
			if rbacErr = errors.Join(rbacErr, yaml.UnmarshalStrict(d, &r)); rbacErr == nil {
				rbacErr = k8s.Create(ctx, &r)
			}
		}
		for _, d := range split("config/policy/rbac-vap.yaml") {
			u := &unstructured.Unstructured{}
			if rbacErr = errors.Join(rbacErr, yaml.UnmarshalStrict(d, &u.Object)); rbacErr == nil {
				rbacErr = k8s.Create(ctx, u)
			}
		}
		pods := []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list", "watch"}}}
		for _, name := range []string{"stackyard-ceiling-pods", "stackyard-ceiling-other"} {
			if rbacErr == nil {
				rbacErr = k8s.Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1.LabelCeiling: "true"}}, Rules: pods})
			}
		}
	})
	if rbacErr != nil {
		t.Fatal(rbacErr)
	}
}

// policyFor creates a ChartPolicy for the System shop in ns, removed with the test.
func policyForShop(t *testing.T, name, ns, ceiling string, kinds ...v1.ChartKind) {
	t.Helper()
	p := policyOf(name+"-"+ns, []string{ns}, []string{"shop"}, ceiling, kinds...)
	if err := k8s.Create(t.Context(), &p); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), &p) })
}

const (
	tplSA = `apiVersion: v1
kind: ServiceAccount
metadata: {name: informer}
`
	tplClusterRBAC = tplSA + `---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: '{{ .Values.stackyard.clusterPrefix | default "" }}pods'}
rules: [{apiGroups: [""], resources: [%s], verbs: [get, list, watch]}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: '{{ .Values.stackyard.clusterPrefix | default "" }}pods'}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: '{{ .Values.stackyard.clusterPrefix | default "" }}pods'}
subjects: [{kind: ServiceAccount, name: informer, namespace: '{{ .Values.stackyard.namespace }}'}]
`
	tplNamespacedRBAC = tplSA + `---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: pods}
rules: [{apiGroups: [""], resources: [%s], verbs: [get, list, watch]}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: pods}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: pods}
subjects: [{kind: ServiceAccount, name: informer, namespace: '{{ .Values.stackyard.namespace }}'}]
`
)

// chartCommit serves a chart made of one template and returns its commit.
func chartCommit(tpl string) string {
	commit := fmt.Sprintf("%040x", 0xc0ffee00+commitSeq.Add(1))
	charts.set(commit, map[string][]byte{
		"Chart.yaml":       []byte("apiVersion: v2\nname: informer\nversion: 0.1.0\n"),
		"templates/a.yaml": []byte(tpl),
	})
	return commit
}

func allKinds() []v1.ChartKind {
	return []v1.ChartKind{"ServiceAccount", "Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding"}
}

// reconcileUntil reconciles until ok accepts the Environment (30s).
func reconcileUntil(t *testing.T, r *EnvironmentReconciler, env *v1.Environment, what string, ok func(*v1.Environment) bool) *v1.Environment {
	t.Helper()
	var got v1.Environment
	defer func() {
		if t.Failed() {
			t.Logf("last status while waiting for %s: %+v", what, got.Status.Conditions)
		}
	}()
	waitFor(t, what, func() bool {
		_, _ = r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &got); err != nil {
			return apierrors.IsNotFound(err)
		}
		return ok(&got)
	})
	return &got
}

func deployedWith(reason string) func(*v1.Environment) bool {
	return func(e *v1.Environment) bool {
		c := condOf(e, CondDeployed)
		return c != nil && c.Reason == reason
	}
}

func TestPolicyConflict(t *testing.T) {
	rbacSetup(t)
	r, env := fixture(t, commitGood, nil)
	policyForShop(t, "a", env.Namespace, "stackyard-ceiling-pods", "Role")
	policyForShop(t, "b", env.Namespace, "stackyard-ceiling-other", "Role")
	got, res, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	c := wantCond(t, got, CondResolved, metav1.ConditionFalse, "PolicyConflict")
	if !strings.Contains(c.Message, "stackyard-ceiling-pods") || !strings.Contains(c.Message, "stackyard-ceiling-other") {
		t.Errorf("message %q must name both ceilings", c.Message)
	}
	wantCond(t, got, CondReady, metav1.ConditionFalse, "PolicyConflict")
	if res.RequeueAfter != 0 || got.Status.Namespace != "" {
		t.Errorf("a conflict applies nothing and waits for a policy change: %+v namespace=%q", res, got.Status.Namespace)
	}
}

func TestPolicyCeilingMissing(t *testing.T) {
	rbacSetup(t)
	r, env := fixture(t, commitGood, nil)
	policyForShop(t, "a", env.Namespace, "stackyard-ceiling-nope", "Role")
	got, res, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	c := wantCond(t, got, CondResolved, metav1.ConditionFalse, "PolicyCeilingMissing")
	if !strings.Contains(c.Message, "stackyard-ceiling-nope") || res.RequeueAfter == 0 {
		t.Errorf("message %q, requeue %v: want the ceiling named and a poll", c.Message, res.RequeueAfter)
	}
}

func TestPolicyNotMatchingChangesNothing(t *testing.T) {
	rbacSetup(t)
	r, env := fixture(t, commitRole, nil) // renders a ClusterRole
	other := policyOf("not-this-system-"+env.Namespace, []string{env.Namespace}, []string{"other"}, "stackyard-ceiling-pods", allKinds()...)
	if err := k8s.Create(t.Context(), &other); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), &other) })
	got, _, err := reconcileOnce(t, r, env)
	if !isTerminal(err) {
		t.Fatalf("err = %v, want terminal", err)
	}
	c := wantCond(t, got, CondDeployed, metav1.ConditionFalse, "RenderRejected")
	if !strings.Contains(c.Message, "ClusterRole not allowed for System "+env.Namespace+"/shop; ask your platform admin to add it to a ChartPolicy") {
		t.Errorf("message = %q", c.Message)
	}
}

func TestPolicyNamespacedRBAC(t *testing.T) {
	rbacSetup(t)
	r, env := fixture(t, chartCommit(fmt.Sprintf(tplNamespacedRBAC, "pods")), nil)
	policyForShop(t, "a", env.Namespace, "stackyard-ceiling-pods", "ServiceAccount", "Role", "RoleBinding")
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	wantCond(t, got, CondDeployed, metav1.ConditionTrue, "Applied")
	ns := got.Status.Namespace
	for _, o := range []client.Object{&corev1.ServiceAccount{}, &rbacv1.Role{}, &rbacv1.RoleBinding{}} {
		name := "informer"
		if _, ok := o.(*corev1.ServiceAccount); !ok {
			name = "pods"
		}
		if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: name}, o); err != nil {
			t.Errorf("%T: %v", o, err)
		}
	}
	// Only the namespaced grants exist: no cluster bindings for a namespaced policy.
	for _, name := range []string{ns + "-ceiling", ns + "-rbac-writer"} {
		if err := k8s.Get(t.Context(), types.NamespacedName{Name: name}, &rbacv1.ClusterRoleBinding{}); !apierrors.IsNotFound(err) {
			t.Errorf("ClusterRoleBinding %s: err = %v, want NotFound", name, err)
		}
	}
	var rb rbacv1.RoleBinding
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "stackyard-ceiling"}, &rb); err != nil || rb.RoleRef.Name != "stackyard-ceiling-pods" {
		t.Errorf("ceiling RoleBinding = %+v, %v", rb, err)
	}
}

// The ceiling is enforced by Kubernetes itself: a Role asking for more is refused.
func TestPolicyCeilingEnforced(t *testing.T) {
	rbacSetup(t)
	// Secrets inside the namespace are held through stackyard-env-apply, so the
	// namespaced case asks for something that is not (pods/exec).
	// Ordered, each with its own ceiling: nothing cluster-scoped is shared between the cases.
	for _, tc := range []struct{ name, tpl, resource string }{
		{"role", tplNamespacedRBAC, "pods/exec"},
		{"clusterrole", tplClusterRBAC, "secrets"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, env := fixture(t, chartCommit(fmt.Sprintf(tc.tpl, "pods, "+tc.resource)), nil)
			// Far past the new-namespace grace period, so a Forbidden is not taken for RBAC propagation.
			later := time.Now().Add(time.Hour)
			r.Now = func() time.Time { return later }
			ceiling := "stackyard-ceiling-pods-" + env.Namespace
			ceilingRole(t, ceiling, map[string]string{v1.LabelCeiling: "true"},
				rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list", "watch"}})
			policyForShop(t, "a", env.Namespace, ceiling, allKinds()...)
			got := reconcileUntil(t, r, env, "ApplyForbidden for the ceiling", func(e *v1.Environment) bool {
				c := condOf(e, CondDeployed)
				return c != nil && c.Reason == "ApplyForbidden" && strings.Contains(c.Message, "attempting to grant RBAC permissions not currently held")
			})
			c := wantCond(t, got, CondDeployed, metav1.ConditionFalse, "ApplyForbidden")
			if !strings.Contains(c.Message, tc.resource) {
				t.Errorf("message = %q, want it to name the refused permission", c.Message)
			}
			wantCond(t, got, CondReady, metav1.ConditionFalse, "ApplyForbidden")
			// A timed retry, not an error: no exponential backoff, and the ceiling watch can wake it sooner.
			if res, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(env)}); err != nil || res.RequeueAfter != systemRetry {
				t.Errorf("reconcile = %+v, %v; want RequeueAfter %v and no error", res, err, systemRetry)
			}
			if got.Status.AppliedRevision != "" {
				t.Errorf("nothing was applied, appliedRevision = %q", got.Status.AppliedRevision)
			}
		})
	}
}

func canListPods(t *testing.T, user string) bool {
	t.Helper()
	sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User:               user,
		ResourceAttributes: &authorizationv1.ResourceAttributes{Verb: "list", Resource: "pods"},
	}}
	if err := k8s.Create(t.Context(), sar); err != nil {
		t.Fatal(err)
	}
	return sar.Status.Allowed
}

// The whole cluster-scoped lifecycle: apply, narrow the policy, delete.
func TestPolicyClusterRBACLifecycle(t *testing.T) {
	rbacSetup(t)
	r, env := fixture(t, chartCommit(fmt.Sprintf(tplClusterRBAC, "pods")), nil)
	rec := record.NewFakeRecorder(50)
	r.Recorder = rec
	policyForShop(t, "a", env.Namespace, "stackyard-ceiling-pods", allKinds()...)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	wantCond(t, got, CondDeployed, metav1.ConditionTrue, "Applied")
	ns := got.Status.Namespace
	prefix := ns + "-"

	// Chart objects: prefixed, labelled, in the inventory (cluster-scoped, so without a namespace).
	var role rbacv1.ClusterRole
	if err := k8s.Get(t.Context(), types.NamespacedName{Name: prefix + "pods"}, &role); err != nil || role.Labels["stackyard.dev/environment-uid"] != string(got.UID) {
		t.Fatalf("ClusterRole = %+v, %v", role.ObjectMeta, err)
	}
	var invRoles int
	for _, ref := range got.Status.Inventory {
		if ref.Kind == "ClusterRole" || ref.Kind == "ClusterRoleBinding" {
			invRoles++
		}
	}
	if invRoles != 2 {
		t.Errorf("inventory = %+v, want the ClusterRole and ClusterRoleBinding", got.Status.Inventory)
	}
	// The informer can list pods cluster-wide; the apply SA holds the ceiling and the writer role.
	waitFor(t, "informer to read pods cluster-wide", func() bool { return canListPods(t, "system:serviceaccount:"+ns+":informer") })
	var ceiling, writer rbacv1.ClusterRoleBinding
	if err := k8s.Get(t.Context(), types.NamespacedName{Name: prefix + "ceiling"}, &ceiling); err != nil || ceiling.RoleRef.Name != "stackyard-ceiling-pods" {
		t.Errorf("ceiling binding = %+v, %v", ceiling, err)
	}
	if err := k8s.Get(t.Context(), types.NamespacedName{Name: prefix + "rbac-writer"}, &writer); err != nil || writer.RoleRef.Name != "stackyard-env-rbac-writer" {
		t.Errorf("writer binding = %+v, %v", writer, err)
	}

	// Prune: the chart drops the cluster-scoped objects (ServiceAccount stays); the manager deletes them.
	dropped := chartCommit(tplSA)
	var cur v1.Environment
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &cur); err != nil {
		t.Fatal(err)
	}
	orig := cur.DeepCopy()
	c := cur.Spec.Components["web"]
	c.Commit = dropped
	cur.Spec.Components["web"] = c
	if err := k8s.Patch(t.Context(), &cur, client.MergeFrom(orig)); err != nil {
		t.Fatal(err)
	}
	reconcileUntil(t, r, env, "the chart's cluster objects to be pruned", func(e *v1.Environment) bool {
		return e.Status.AppliedRevision != "" && e.Status.AppliedRevision != got.Status.AppliedRevision && len(e.Status.Inventory) == 1
	})
	if exists(t, types.NamespacedName{Name: prefix + "pods"}, &rbacv1.ClusterRole{}) || exists(t, types.NamespacedName{Name: prefix + "pods"}, &rbacv1.ClusterRoleBinding{}) {
		t.Error("pruned cluster-scoped objects are still there")
	}

	// Policy removed: the grants go at once; the next apply of RBAC is refused.
	if err := k8s.Delete(t.Context(), &v1.ChartPolicy{ObjectMeta: metav1.ObjectMeta{Name: "a-" + env.Namespace}}); err != nil {
		t.Fatal(err)
	}
	reconcileUntil(t, r, env, "grants revoked", func(*v1.Environment) bool {
		return !exists(t, types.NamespacedName{Name: prefix + "ceiling"}, &rbacv1.ClusterRoleBinding{}) &&
			!exists(t, types.NamespacedName{Name: prefix + "rbac-writer"}, &rbacv1.ClusterRoleBinding{}) &&
			!exists(t, types.NamespacedName{Namespace: ns, Name: "stackyard-rbac"}, &rbacv1.RoleBinding{})
	})
	// The ServiceAccount the chart still ships is no longer allowed: it is deleted and the chart refused.
	final := reconcileUntil(t, r, env, "RenderRejected after the policy is gone", deployedWith("RenderRejected"))
	if exists(t, types.NamespacedName{Namespace: ns, Name: "informer"}, &corev1.ServiceAccount{}) {
		t.Error("the ServiceAccount of a kind no policy allows any more must be deleted")
	}
	if len(final.Status.Inventory) != 0 {
		t.Errorf("inventory = %+v, want the revoked objects removed", final.Status.Inventory)
	}
	var sawRevoked bool
	for len(rec.Events) > 0 {
		sawRevoked = sawRevoked || strings.Contains(<-rec.Events, "PolicyRevoked")
	}
	if !sawRevoked {
		t.Error("want a PolicyRevoked Warning Event listing what was deleted")
	}
	if c := condOf(final, CondDeployed); !strings.Contains(c.Message, "ServiceAccount not allowed for System") {
		t.Errorf("message = %q", c.Message)
	}

	// Delete: everything cluster-scoped goes, whatever happened to the policy.
	if err := k8s.Create(t.Context(), &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: prefix + "stray", Labels: map[string]string{"stackyard.dev/environment-uid": string(got.UID)}}}); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(t.Context(), final); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	if exists(t, types.NamespacedName{Name: prefix + "stray"}, &rbacv1.ClusterRole{}) {
		t.Error("teardown must sweep ClusterRoles labelled with the environment UID")
	}
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &v1.Environment{}); !apierrors.IsNotFound(err) {
		t.Errorf("environment should be gone, Get err = %v", err)
	}
}

// Teardown after the chart objects exist must remove them even though the
// apply identity's own writer grant is the first thing revoked.
func TestPolicyTeardownRemovesClusterObjects(t *testing.T) {
	rbacSetup(t)
	r, env := fixture(t, chartCommit(fmt.Sprintf(tplClusterRBAC, "pods")), nil)
	policyForShop(t, "a", env.Namespace, "stackyard-ceiling-pods", allKinds()...)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	prefix := got.Status.Namespace + "-"
	if !exists(t, types.NamespacedName{Name: prefix + "pods"}, &rbacv1.ClusterRole{}) {
		t.Fatal("ClusterRole not applied")
	}
	if err := k8s.Delete(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"pods", "ceiling", "rbac-writer"} {
		if exists(t, types.NamespacedName{Name: prefix + name}, &rbacv1.ClusterRole{}) || exists(t, types.NamespacedName{Name: prefix + name}, &rbacv1.ClusterRoleBinding{}) {
			t.Errorf("%s survived teardown", prefix+name)
		}
	}
}

func TestPolicyWatchWakesEnvironments(t *testing.T) {
	needEnv(t)
	r, env := fixture(t, commitGood, nil)
	other := &v1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "bob", Namespace: env.Namespace}, Spec: v1.EnvironmentSpec{SystemName: "other-system"}}
	if err := k8s.Create(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		systems []string
		want    int
	}{
		"whole namespace": {nil, 2},
		"one system":      {[]string{"shop"}, 1},
		"no such system":  {[]string{"nope"}, 0},
	} {
		p := policyOf("w", []string{env.Namespace, "empty-ns"}, tc.systems, "", "ServiceAccount")
		if got := r.envsForPolicy(t.Context(), &p); len(got) != tc.want {
			t.Errorf("%s: %d requests, want %d: %v", name, len(got), tc.want, got)
		}
	}
}

// The apply identity's admission policy: whatever the chart renders, an
// environment cannot write cluster RBAC outside its own prefix.
func TestApplyScopePolicy(t *testing.T) {
	rbacSetup(t)
	r, env := fixture(t, chartCommit(tplSA), nil)
	policyForShop(t, "a", env.Namespace, "stackyard-ceiling-pods", allKinds()...)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	ns := got.Status.Namespace
	c, err := r.Applier.ImpersonatedClient(got, ns)
	if err != nil {
		t.Fatal(err)
	}
	role := func(name string) *rbacv1.ClusterRole {
		return &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	waitFor(t, "the writer grant and the policy to take effect", func() bool {
		err := c.Create(t.Context(), role("unprefixed-probe"))
		return err != nil && strings.Contains(err.Error(), "may only write cluster-scoped RBAC named")
	})
	if err := c.Create(t.Context(), role(ns+"-mine")); err != nil {
		t.Fatalf("own prefix must be allowed: %v", err)
	}
	sub := []rbacv1.Subject{{Kind: "ServiceAccount", Name: "x", Namespace: ns}}
	binding := func(name, ref string, subjects []rbacv1.Subject) *rbacv1.ClusterRoleBinding {
		return &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}, Subjects: subjects,
			RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: ref}}
	}
	if err := k8s.Create(t.Context(), role("sy-00000000-bob-mine")); err != nil { // so the binding is judged by the policy, not by a missing role
		t.Fatal(err)
	}
	denied := map[string]client.Object{
		"another environment's prefix":    role("sy-00000000-bob-mine"),
		"binding with an unprefixed name": binding("plain", ns+"-mine", sub),
		"binding to an unprefixed role":   binding(ns+"-b1", "view", sub),
		"binding to another env's role":   binding(ns+"-b2", "sy-00000000-bob-mine", sub),
		"binding a user":                  binding(ns+"-b3", ns+"-mine", []rbacv1.Subject{{Kind: "User", Name: "mallory"}}),
		"binding another namespace's SA":  binding(ns+"-b4", ns+"-mine", []rbacv1.Subject{{Kind: "ServiceAccount", Name: "x", Namespace: "kube-system"}}),
	}
	for name, o := range denied {
		if err := c.Create(t.Context(), o); err == nil || !strings.Contains(err.Error(), "stackyard-apply-scope") {
			t.Errorf("%s: err = %v, want denied by the apply policy", name, err)
		}
	}
	if err := c.Create(t.Context(), binding(ns+"-ok", ns+"-mine", sub)); err != nil {
		t.Errorf("a binding of its own role to its own ServiceAccount must be allowed: %v", err)
	}
	// Deleting someone else's role is out of reach too (the policy sees the old object).
	victim := role("victim-" + ns)
	if err := k8s.Create(t.Context(), victim); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(t.Context(), victim); err == nil || !strings.Contains(err.Error(), "stackyard-apply-scope") {
		t.Errorf("deleting an unprefixed ClusterRole: err = %v, want denied", err)
	}
}

// The manager holds bind on every ClusterRole; this policy is what keeps that
// from being cluster-admin, and from handing anything to a subject of its choice.
func TestManagerRBACPolicy(t *testing.T) {
	rbacSetup(t)
	ctx := t.Context()
	const user = "system:serviceaccount:rbac-vap:stackyard-manager"
	// Everything the manager's own role would allow, so only the admission policy can refuse.
	if err := k8s.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "vap-rbac-test-manager-admin"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "stackyard-manager", Namespace: "rbac-vap"}},
	}); err != nil {
		t.Fatal(err)
	}
	cfg := rest.CopyConfig(testRest)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user}
	m, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "sy-rbacvap-", Labels: map[string]string{"stackyard.dev/environment-uid": "u1"}}}
	if err := k8s.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	owned := map[string]string{"stackyard.dev/environment-uid": "u1"}
	ref := func(kind, name string) rbacv1.RoleRef {
		return rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: kind, Name: name}
	}
	applySA := func(ns string) []rbacv1.Subject {
		return []rbacv1.Subject{{Kind: "ServiceAccount", Name: "stackyard-apply", Namespace: ns}}
	}
	rb := func(kind, name string, subjects []rbacv1.Subject) *rbacv1.RoleBinding {
		return &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{GenerateName: "b-", Namespace: ns.Name}, RoleRef: ref(kind, name), Subjects: subjects}
	}
	crb := func(name string, labels map[string]string, role string, subjects []rbacv1.Subject) *rbacv1.ClusterRoleBinding {
		return &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}, RoleRef: ref("ClusterRole", role), Subjects: subjects}
	}
	isDenied := func(err error) bool { return err != nil && strings.Contains(err.Error(), "may only") }

	waitFor(t, "the policy to refuse cluster-admin", func() bool { return isDenied(m.Create(ctx, rb("ClusterRole", "cluster-admin", applySA(ns.Name)))) })
	for _, name := range []string{"admin", "edit", "view", "system:masters", "stackyard-ceiling"} { // the last has no trailing dash
		if err := m.Create(ctx, rb("ClusterRole", name, applySA(ns.Name))); !isDenied(err) {
			t.Errorf("RoleBinding to %s: err = %v, want denied", name, err)
		}
	}
	if err := m.Create(ctx, rb("Role", "stackyard-env-apply", applySA(ns.Name))); !isDenied(err) {
		t.Errorf("RoleBinding to a Role named like a stackyard role: err = %v, want denied", err)
	}
	// The roleRef is fine; the subject is not.
	for name, subjects := range map[string][]rbacv1.Subject{
		"no subjects":           nil,
		"a user":                {{Kind: "User", Name: "mallory"}},
		"a group":               {{Kind: "Group", Name: "system:authenticated"}},
		"another namespace":     applySA("kube-system"),
		"another SA name":       {{Kind: "ServiceAccount", Name: "default", Namespace: ns.Name}},
		"the apply SA and more": append(applySA(ns.Name), rbacv1.Subject{Kind: "User", Name: "mallory"}),
	} {
		if err := m.Create(ctx, rb("ClusterRole", "stackyard-env-apply", subjects)); !isDenied(err) {
			t.Errorf("RoleBinding to stackyard-env-apply with %s: err = %v, want denied", name, err)
		}
	}
	for _, name := range []string{"stackyard-env-apply", "stackyard-env-sa", "stackyard-env-rbac", "stackyard-env-rbac-writer", "stackyard-ceiling-pods", "stackyard-ceiling-anything"} {
		if err := m.Create(ctx, rb("ClusterRole", name, applySA(ns.Name))); err != nil {
			t.Errorf("RoleBinding to %s must be allowed: %v", name, err)
		}
	}

	n := ns.Name // sy-rbacvap-xxxxx
	denied := map[string]*rbacv1.ClusterRoleBinding{
		"cluster-admin":                    crb(n+"-ceiling", owned, "cluster-admin", applySA(n)),
		"env-apply, wrong name":            crb(n+"-ceiling", owned, "stackyard-env-apply", applySA(n)),
		"ceiling named as the writer":      crb(n+"-rbac-writer", owned, "stackyard-ceiling-pods", applySA(n)),
		"writer named as the ceiling":      crb(n+"-ceiling", owned, "stackyard-env-rbac-writer", applySA(n)),
		"not a ceiling/writer name":        crb("sy-vap-1", owned, "stackyard-ceiling-pods", applySA(n)),
		"not sy-*":                         crb("other-vap-ceiling", owned, "stackyard-ceiling-pods", applySA("other-vap")),
		"no environment label":             crb(n+"-ceiling", nil, "stackyard-ceiling-pods", applySA(n)),
		"an arbitrary subject":             crb(n+"-ceiling", owned, "stackyard-ceiling-pods", []rbacv1.Subject{{Kind: "User", Name: "mallory"}}),
		"the apply SA of another env":      crb(n+"-ceiling", owned, "stackyard-ceiling-pods", applySA("sy-00000000-bob")),
		"subject not in the named ns":      crb(n+"-ceiling", owned, "stackyard-ceiling-pods", applySA("kube-system")),
		"two subjects":                     crb(n+"-ceiling", owned, "stackyard-ceiling-pods", append(applySA(n), applySA("kube-system")...)),
		"no subjects":                      crb(n+"-ceiling", owned, "stackyard-ceiling-pods", nil),
		"stackyard-env-apply cluster-wide": crb(n+"-rbac-writer", owned, "stackyard-env-apply", applySA(n)),
	}
	for name, o := range denied {
		if err := m.Create(ctx, o); !isDenied(err) {
			t.Errorf("ClusterRoleBinding (%s): err = %v, want denied", name, err)
		}
	}
	for _, ok := range []*rbacv1.ClusterRoleBinding{
		crb(n+"-ceiling", owned, "stackyard-ceiling-pods", applySA(n)),
		crb(n+"-rbac-writer", owned, "stackyard-env-rbac-writer", applySA(n)),
	} {
		if err := m.Create(ctx, ok); err != nil {
			t.Fatalf("%s must be allowed: %v", ok.Name, err)
		}
		if err := m.Delete(ctx, ok); err != nil {
			t.Errorf("deleting %s must be allowed: %v", ok.Name, err)
		}
	}

	// Deleting and updating cluster RBAC: only sy-* objects with the label.
	for name, labels := range map[string]map[string]string{"cluster-role-plain": nil, "sy-vap-unlabelled": nil, "other-labelled": owned} {
		if err := k8s.Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}); err != nil {
			t.Fatal(err)
		}
		if err := m.Delete(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}}); !isDenied(err) {
			t.Errorf("deleting ClusterRole %s: err = %v, want denied", name, err)
		}
	}
	if err := k8s.Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "sy-vap-owned", Labels: owned}}); err != nil {
		t.Fatal(err)
	}
	if err := m.Delete(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "sy-vap-owned"}}); err != nil {
		t.Errorf("deleting an owned ClusterRole must be allowed: %v", err)
	}
	foreign := crb(n+"-ceiling", nil, "stackyard-ceiling-pods", applySA(n))
	if err := k8s.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	claim := foreign.DeepCopy()
	claim.Labels = owned
	if err := m.Update(ctx, claim); !isDenied(err) {
		t.Errorf("claiming a foreign sy-* binding by labelling it: err = %v, want denied", err)
	}
	if err := m.Delete(ctx, foreign); !isDenied(err) {
		t.Errorf("deleting a foreign sy-* binding: err = %v, want denied", err)
	}
}

// Whatever a chart renders, an environment cannot make a ClusterRole that
// injects rules into built-in roles.
func TestApplyScopeRejectsAggregation(t *testing.T) {
	rbacSetup(t)
	r, env := fixture(t, chartCommit(tplSA), nil)
	policyForShop(t, "a", env.Namespace, "stackyard-ceiling-pods", allKinds()...)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	ns := got.Status.Namespace
	c, err := r.Applier.ImpersonatedClient(got, ns)
	if err != nil {
		t.Fatal(err)
	}
	role := func(name string, labels map[string]string, agg *rbacv1.AggregationRule) *rbacv1.ClusterRole {
		return &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}, AggregationRule: agg}
	}
	waitFor(t, "the writer grant to take effect", func() bool {
		err := c.Create(t.Context(), role(ns+"-probe", nil, nil))
		return err == nil || strings.Contains(err.Error(), "stackyard-apply-scope")
	})
	denied := map[string]*rbacv1.ClusterRole{
		"aggregationRule":       role(ns+"-agg", nil, &rbacv1.AggregationRule{ClusterRoleSelectors: []metav1.LabelSelector{{MatchLabels: map[string]string{"a": "b"}}}}),
		"aggregate-to-edit":     role(ns+"-edit", map[string]string{"rbac.authorization.k8s.io/aggregate-to-edit": "true"}, nil),
		"aggregate-to-anything": role(ns+"-any", map[string]string{"rbac.authorization.k8s.io/aggregate-to-x": "true"}, nil),
		"bootstrapping label":   role(ns+"-boot", map[string]string{"kubernetes.io/bootstrapping": "rbac-defaults"}, nil),
	}
	for name, o := range denied {
		if err := c.Create(t.Context(), o); err == nil || !strings.Contains(err.Error(), "stackyard-apply-scope") && !strings.Contains(err.Error(), "aggregationRule") {
			t.Errorf("%s on create: err = %v, want denied by the apply policy", name, err)
		}
	}
	// UPDATE too: an existing own role cannot be turned into an aggregator.
	own := role(ns+"-own", map[string]string{"app": "x"}, nil)
	if err := c.Create(t.Context(), own); err != nil {
		t.Fatalf("a plain own ClusterRole must be allowed: %v", err)
	}
	own.Labels["rbac.authorization.k8s.io/aggregate-to-admin"] = "true"
	if err := c.Update(t.Context(), own); err == nil || !strings.Contains(err.Error(), "stackyard-apply-scope") {
		t.Errorf("aggregate label on update: err = %v, want denied", err)
	}
}

func TestCeilingProblem(t *testing.T) {
	ok := map[string]string{v1.LabelCeiling: "true"}
	rule := func(groups, res, verbs []string) rbacv1.PolicyRule {
		return rbacv1.PolicyRule{APIGroups: groups, Resources: res, Verbs: verbs}
	}
	role := func(labels map[string]string, rules ...rbacv1.PolicyRule) *rbacv1.ClusterRole {
		return &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: v1.CeilingPrefix + "x", Labels: labels}, Rules: rules}
	}
	pods := rule([]string{""}, []string{"pods"}, []string{"get", "list", "watch"})
	tests := []struct {
		name string
		role *rbacv1.ClusterRole
		want string // substring of the problem; "" = usable
	}{
		{"plain", role(ok, pods), ""},
		{"name without the prefix", &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "cluster-admin", Labels: ok}, Rules: []rbacv1.PolicyRule{pods}}, v1.CeilingPrefix},
		{"no label", role(nil, pods), "stackyard.dev/ceiling=true"},
		{"label not true", role(map[string]string{v1.LabelCeiling: "yes"}, pods), "stackyard.dev/ceiling=true"},
		{"aggregationRule", &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: v1.CeilingPrefix + "x", Labels: ok}, AggregationRule: &rbacv1.AggregationRule{}}, "aggregationRule"},
		{"wildcard verb", role(ok, rule([]string{""}, []string{"pods"}, []string{"*"})), "wildcard"},
		{"wildcard resource", role(ok, rule([]string{""}, []string{"*"}, []string{"get"})), "wildcard"},
		{"wildcard group", role(ok, rule([]string{"*"}, []string{"pods"}, []string{"get"})), "wildcard"},
		{"escalate", role(ok, rule([]string{"rbac.authorization.k8s.io"}, []string{"clusterroles"}, []string{"escalate"})), "escalate"},
		{"bind", role(ok, rule([]string{"rbac.authorization.k8s.io"}, []string{"clusterroles"}, []string{"bind"})), "bind"},
		{"impersonate", role(ok, rule([]string{""}, []string{"users"}, []string{"impersonate"})), "impersonate"},
		{"nonResourceURLs", role(ok, rbacv1.PolicyRule{NonResourceURLs: []string{"/metrics"}, Verbs: []string{"get"}}), "nonResourceURLs"},
		{"second rule is bad", role(ok, pods, rule([]string{""}, []string{"pods"}, []string{"*"})), "wildcard"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ceilingProblem(tc.role)
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Errorf("ceilingProblem = %q, want %q", got, tc.want)
			}
		})
	}
}

func ceilingRole(t *testing.T, name string, labels map[string]string, rules ...rbacv1.PolicyRule) {
	t.Helper()
	r := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}, Rules: rules}
	if err := k8s.Create(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), r) })
}

// A policy that cannot be trusted grants nothing: the environment stops, and
// the grants it had are removed.
func TestPolicyFailsClosed(t *testing.T) {
	rbacSetup(t)
	r, env := fixture(t, chartCommit(fmt.Sprintf(tplClusterRBAC, "pods")), nil)
	policyForShop(t, "a", env.Namespace, "stackyard-ceiling-pods", allKinds()...)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	ns := got.Status.Namespace
	granted := func() bool {
		return exists(t, types.NamespacedName{Name: ns + "-ceiling"}, &rbacv1.ClusterRoleBinding{})
	}
	if !granted() {
		t.Fatal("the cluster grants must exist before the policy turns bad")
	}
	// Ordered: "invalid ceiling" leaves policy a pointing at the bad ceiling, so
	// the "grants again" step after "conflict" only holds if conflict runs first.
	for _, tc := range []struct {
		name  string
		setup func() (reason, contains string)
	}{
		{name: "conflict", setup: func() (string, string) {
			policyForShop(t, "b", env.Namespace, "stackyard-ceiling-other", allKinds()...)
			return "PolicyConflict", "stackyard-ceiling-other"
		}},
		{name: "invalid ceiling", setup: func() (string, string) {
			ceilingRole(t, "stackyard-ceiling-wild-"+env.Namespace, map[string]string{v1.LabelCeiling: "true"},
				rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"*"}, Verbs: []string{"get"}})
			p := policyOf("c-"+env.Namespace, []string{env.Namespace}, []string{"shop"}, "stackyard-ceiling-wild-"+env.Namespace, "Role")
			// replace policy a's ceiling instead of adding a second policy (that would be a conflict)
			var a v1.ChartPolicy
			if err := k8s.Get(t.Context(), types.NamespacedName{Name: "a-" + env.Namespace}, &a); err != nil {
				t.Fatal(err)
			}
			a.Spec.CeilingClusterRole = p.Spec.CeilingClusterRole
			if err := k8s.Update(t.Context(), &a); err != nil {
				t.Fatal(err)
			}
			return "PolicyCeilingInvalid", "wildcard"
		}},
	} {
		name := tc.name
		t.Run(name, func(t *testing.T) {
			reason, contains := tc.setup()
			cur := reconcileUntil(t, r, env, name, func(e *v1.Environment) bool {
				c := condOf(e, CondResolved)
				return c != nil && c.Reason == reason
			})
			if c := condOf(cur, CondResolved); !strings.Contains(c.Message, contains) {
				t.Errorf("message = %q, want %q in it", c.Message, contains)
			}
			wantCond(t, cur, CondReady, metav1.ConditionFalse, reason)
			if granted() {
				t.Error("the grants must be removed while the policy is unusable")
			}
		})
		if name == "conflict" {
			// Back to a working policy for the next case.
			_ = k8s.Delete(t.Context(), &v1.ChartPolicy{ObjectMeta: metav1.ObjectMeta{Name: "b-" + env.Namespace}})
			reconcileUntil(t, r, env, "grants again", func(*v1.Environment) bool { return granted() })
		}
	}
}

func TestPolicyCeilingNotLabelledIsInvalid(t *testing.T) {
	rbacSetup(t)
	ceilingRole(t, "stackyard-ceiling-unlabelled", nil, rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}})
	r, env := fixture(t, commitGood, nil)
	policyForShop(t, "a", env.Namespace, "stackyard-ceiling-unlabelled", "Role")
	got, res, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	c := wantCond(t, got, CondResolved, metav1.ConditionFalse, "PolicyCeilingInvalid")
	if !strings.Contains(c.Message, "stackyard.dev/ceiling=true") || res.RequeueAfter == 0 {
		t.Errorf("message %q, requeue %v", c.Message, res.RequeueAfter)
	}
}

// roleRef is immutable: switching the policy to another ceiling replaces the bindings.
func TestPolicyChangedCeiling(t *testing.T) {
	rbacSetup(t)
	r, env := fixture(t, chartCommit(fmt.Sprintf(tplClusterRBAC, "pods")), nil)
	policyForShop(t, "a", env.Namespace, "stackyard-ceiling-pods", allKinds()...)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	ns := got.Status.Namespace
	var p v1.ChartPolicy
	if err := k8s.Get(t.Context(), types.NamespacedName{Name: "a-" + env.Namespace}, &p); err != nil {
		t.Fatal(err)
	}
	p.Spec.CeilingClusterRole = "stackyard-ceiling-other"
	if err := k8s.Update(t.Context(), &p); err != nil {
		t.Fatal(err)
	}
	reconcileUntil(t, r, env, "bindings to follow the new ceiling", func(*v1.Environment) bool {
		var crb rbacv1.ClusterRoleBinding
		var rb rbacv1.RoleBinding
		return k8s.Get(t.Context(), types.NamespacedName{Name: ns + "-ceiling"}, &crb) == nil && crb.RoleRef.Name == "stackyard-ceiling-other" &&
			k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "stackyard-ceiling"}, &rb) == nil && rb.RoleRef.Name == "stackyard-ceiling-other"
	})
}

// A policy edit (narrow, delete, move) wakes the Environments it used to cover as well as those it covers now.
func TestPolicyWatchHandler(t *testing.T) {
	needEnv(t)
	r, env := fixture(t, commitGood, nil)
	h := handler.EnqueueRequestsFromMapFunc(r.envsForPolicy)
	queue := func() workqueue.TypedRateLimitingInterface[reconcile.Request] {
		q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
		t.Cleanup(q.ShutDown)
		return q
	}
	wide := policyOf("w", []string{env.Namespace}, nil, "", "ServiceAccount")
	narrow := policyOf("w", []string{"elsewhere"}, nil, "", "ServiceAccount") // no longer selects env's namespace
	q := queue()
	h.Update(t.Context(), event.UpdateEvent{ObjectOld: &wide, ObjectNew: &narrow}, q)
	if q.Len() != 1 {
		t.Errorf("narrowing: %d Environments woken, want the one that was dropped", q.Len())
	}
	q = queue()
	h.Delete(t.Context(), event.DeleteEvent{Object: &wide}, q)
	if q.Len() != 1 {
		t.Errorf("deleting: %d Environments woken, want 1", q.Len())
	}
	q = queue()
	h.Create(t.Context(), event.CreateEvent{Object: &wide}, q)
	if q.Len() != 1 {
		t.Errorf("creating: %d Environments woken, want 1", q.Len())
	}
	key := types.NamespacedName{Namespace: env.Namespace, Name: env.Name}
	if got := r.envsForPolicy(t.Context(), &wide); len(got) != 1 || got[0].NamespacedName != key {
		t.Errorf("envsForPolicy = %v, want %v", got, key)
	}
}

// Widening a ceiling wakes the Environments whose policy uses it.
func TestEnvsForCeiling(t *testing.T) {
	rbacSetup(t)
	r, env := fixture(t, commitGood, nil)
	policyForShop(t, "a", env.Namespace, "stackyard-ceiling-pods", "Role")
	if got := r.envsForCeiling(t.Context(), &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "stackyard-ceiling-pods"}}); len(got) != 1 || got[0].Name != env.Name {
		t.Errorf("envsForCeiling(its ceiling) = %v, want the Environment", got)
	}
	if got := r.envsForCeiling(t.Context(), &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "stackyard-ceiling-unrelated"}}); len(got) != 0 {
		t.Errorf("envsForCeiling(unrelated) = %v, want none", got)
	}
}

func TestNamespaceUsable(t *testing.T) {
	needEnv(t)
	r := reconciler()
	name := newNS(t)
	if ok, err := r.namespaceUsable(t.Context(), name); !ok || err != nil {
		t.Errorf("a live namespace: %v, %v", ok, err)
	}
	if ok, err := r.namespaceUsable(t.Context(), "no-such-namespace"); ok || err != nil {
		t.Errorf("a missing namespace: %v, %v; want not usable and no error", ok, err)
	}
	// envtest has no namespace controller, so a deleted namespace stays Terminating.
	if err := k8s.Delete(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.namespaceUsable(t.Context(), name); ok || err != nil {
		t.Errorf("a terminating namespace: %v, %v; want not usable and no error", ok, err)
	}
}

func TestSetupRequiresUncachedReader(t *testing.T) {
	r := &EnvironmentReconciler{Applier: &apply.Applier{}}
	if err := r.SetupWithManager(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "Reader") {
		t.Errorf("err = %v, want a refusal naming the missing Reader", err)
	}
}

// A chart's cluster-scoped object that already belongs to something else is refused, not taken over.
func TestClusterObjectConflict(t *testing.T) {
	rbacSetup(t)
	r, env := fixture(t, chartCommit(fmt.Sprintf(tplClusterRBAC, "pods")), nil)
	policyForShop(t, "a", env.Namespace, "stackyard-ceiling-pods", allKinds()...)
	prefix := apply.NamespaceName(env.UID, env.Name) + "-"
	squatter := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: prefix + "pods", Labels: map[string]string{"stackyard.dev/environment-uid": "someone-else"}}}
	if err := k8s.Create(t.Context(), squatter); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), squatter) })
	got := reconcileUntil(t, r, env, "ClusterObjectConflict", deployedWith("ClusterObjectConflict"))
	c := wantCond(t, got, CondDeployed, metav1.ConditionFalse, "ClusterObjectConflict")
	if !strings.Contains(c.Message, prefix+"pods") {
		t.Errorf("message = %q, want the object named", c.Message)
	}
	var cur rbacv1.ClusterRole
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(squatter), &cur); err != nil || cur.Labels["stackyard.dev/environment-uid"] != "someone-else" {
		t.Errorf("the object was taken over: %v %v", cur.Labels, err)
	}
}

// failList is a Reader whose lists fail.
type failList struct{ client.Reader }

func (failList) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("apiserver down")
}

// A teardown that cannot delete the cluster-scoped objects keeps the finalizer and says why.
func TestTeardownFailureIsReported(t *testing.T) {
	needEnv(t)
	r, env := fixture(t, commitGood, nil)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	r.Applier = &apply.Applier{Client: k8s, Reader: failList{k8s}, Config: testRest, Scheme: scheme}
	before := errCount("ClusterRBACDelete")
	_, err = r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(env)})
	if err == nil {
		t.Fatal("want the teardown error")
	}
	var cur v1.Environment
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &cur); err != nil {
		t.Fatalf("the Environment must stay (finalizer held): %v", err)
	}
	wantCondNoGen(t, &cur, CondDeprovisioned, metav1.ConditionFalse, "TeardownFailed")
	if errCount("ClusterRBACDelete")-before != 1 {
		t.Error("the ClusterRBACDelete metric must move")
	}
}

func wantCondNoGen(t *testing.T, env *v1.Environment, typ string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	if c := condOf(env, typ); c == nil || c.Status != status || c.Reason != reason {
		t.Fatalf("condition %s = %+v, want %s/%s", typ, c, status, reason)
	}
}

// An orphaned environment says its grant bindings are left too.
func TestOrphanListsGrantBindings(t *testing.T) {
	needEnv(t)
	r, env := fixture(t, commitGood, nil)
	rec := record.NewFakeRecorder(10)
	r.Recorder = rec
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	orig := got.DeepCopy()
	got.Annotations = map[string]string{AnnotationOrphan: "true"}
	if err := k8s.Patch(t.Context(), got, client.MergeFrom(orig)); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	ns := apply.NamespaceName(got.UID, got.Name)
	select {
	case e := <-rec.Events:
		for _, want := range []string{"ClusterRoleBinding/" + ns + "-ceiling", "ClusterRoleBinding/" + ns + "-rbac-writer"} {
			if !strings.Contains(e, want) {
				t.Errorf("event %q does not list %s", e, want)
			}
		}
	default:
		t.Error("no Orphaned event")
	}
}

func TestForbiddenMessage(t *testing.T) {
	denied := apierrors.NewForbidden(schema.GroupResource{Group: "rbac.authorization.k8s.io", Resource: "clusterroles"}, "x", errors.New("escalation"))
	named := forbiddenMessage(&apply.ObjectError{Kind: "ClusterRole", Name: "sy-1-web-pods", Err: denied})
	if !strings.Contains(named, `ClusterRole "sy-1-web-pods"`) || !strings.Contains(named, "ceiling") || !strings.Contains(named, "escalation") {
		t.Errorf("message %q must name the object, the ceiling and the API server's reason", named)
	}
	generic := forbiddenMessage(denied)
	if strings.Contains(generic, `ClusterRole "`) || !strings.Contains(generic, "escalation") {
		t.Errorf("message %q must be generic and keep the reason", generic)
	}
}

func exists(t *testing.T, key types.NamespacedName, obj client.Object) bool {
	t.Helper()
	err := k8s.Get(t.Context(), key, obj)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}
