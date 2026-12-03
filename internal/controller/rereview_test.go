package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/apply"
)

// conflictingStatus makes every status patch lose the optimistic-lock race.
func conflictingStatus(c client.Client) client.Client { return statusConflict{c} }

type statusConflict struct{ client.Client }

func (c statusConflict) Status() client.SubResourceWriter {
	return conflictWriter{c.Client.Status()}
}

type conflictWriter struct{ client.SubResourceWriter }

func (conflictWriter) Patch(context.Context, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
	return apierrors.NewConflict(schema.GroupResource{Group: "stackyard.dev", Resource: "environments"}, "alice", errors.New("the object has been modified"))
}

// A lost status-patch race is requeued quietly (nil error, 100-200ms), but
// only when the deploy itself succeeded: a real deploy error is never dropped.
func TestStatusConflictRequeuesQuietlyButKeepsDeployErrors(t *testing.T) {
	t.Run("no deploy error", func(t *testing.T) {
		r, env := fixture(t, commitGood, func(_ *v1.System, e *v1.Environment) { e.Spec.SystemName = "nope" }) // SystemNotFound: nil error
		r.Client = conflictingStatus(r.Client)
		res, err := reconcileRaw(t, r, env)
		if err != nil || res.RequeueAfter < conflictRetry || res.RequeueAfter >= 2*conflictRetry {
			t.Fatalf("err = %v, requeue = %v, want nil and [%v, %v)", err, res.RequeueAfter, conflictRetry, 2*conflictRetry)
		}
	})
	t.Run("deploy error", func(t *testing.T) {
		r, env := fixture(t, commitGood, func(_ *v1.System, e *v1.Environment) { e.Spec.Components = nil }) // no GitHub client: ResolveFailed, plain error
		r.Client = conflictingStatus(r.Client)
		_, err := reconcileRaw(t, r, env)
		if err == nil || apierrors.IsConflict(err) {
			t.Fatalf("err = %v, want the deploy error", err)
		}
	})
	t.Run("terminal deploy error", func(t *testing.T) {
		r, env := fixture(t, commitRole, nil) // RenderRejected: terminal
		r.Client = conflictingStatus(r.Client)
		if _, err := reconcileRaw(t, r, env); !isTerminal(err) {
			t.Fatalf("err = %v, want the terminal error", err)
		}
	})
}

// reconcileRaw runs one Reconcile and returns exactly what it returned.
func reconcileRaw(t *testing.T, r *EnvironmentReconciler, env *v1.Environment) (reconcile.Result, error) {
	t.Helper()
	return r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(env)})
}

// failReaderGet is a Reader whose Gets of the objects match selects fail.
type failReaderGet struct {
	client.Reader
	match func(client.Object) bool
}

func (f failReaderGet) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if f.match(obj) {
		return errors.New("apiserver down: secret-detail")
	}
	return f.Reader.Get(ctx, key, obj, opts...)
}

func isClusterRoleObj(o client.Object) bool { _, ok := o.(*rbacv1.ClusterRole); return ok }

// grantedEnv is an Environment with a cluster-wide ChartPolicy that has been
// reconciled once, so its grant bindings exist.
func grantedEnv(t *testing.T) (*EnvironmentReconciler, *v1.Environment, string) {
	t.Helper()
	rbacSetup(t)
	r, env := fixture(t, chartCommit(fmt.Sprintf(tplClusterRBAC, "pods")), nil)
	policyForShop(t, "a", env.Namespace, "stackyard-ceiling-pods", allKinds()...)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	ns := got.Status.Namespace
	for _, name := range []string{ns + "-ceiling", ns + "-rbac-writer"} {
		if !exists(t, types.NamespacedName{Name: name}, &rbacv1.ClusterRoleBinding{}) {
			t.Fatalf("ClusterRoleBinding %s must exist before the test breaks the policy", name)
		}
	}
	return r, env, ns
}

func clusterGrantsExist(t *testing.T, ns string) bool {
	t.Helper()
	return exists(t, types.NamespacedName{Name: ns + "-ceiling"}, &rbacv1.ClusterRoleBinding{}) ||
		exists(t, types.NamespacedName{Name: ns + "-rbac-writer"}, &rbacv1.ClusterRoleBinding{})
}

// A ChartPolicy List error and a ceiling Get error (not NotFound) are
// unknowns, and an unknown policy grants nothing: the grants go, the
// condition says why without the raw error, and the error is returned to retry.
func TestPolicyReadErrorsFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		breakIt func(*EnvironmentReconciler)
		metric  string
	}{
		{"ChartPolicy list", func(r *EnvironmentReconciler) {
			r.Client = listKindFails{r.Client, func(l client.ObjectList) bool { _, ok := l.(*v1.ChartPolicyList); return ok }}
		}, "PolicyList"},
		{"ceiling get", func(r *EnvironmentReconciler) { r.APIReader = failReaderGet{r.APIReader, isClusterRoleObj} }, "CeilingGet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, env, ns := grantedEnv(t)
			tc.breakIt(r)
			before := errCount(tc.metric)
			_, err := reconcileRaw(t, r, env)
			if err == nil {
				t.Fatal("want the read error returned so the reconcile is retried")
			}
			var got v1.Environment
			if gerr := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &got); gerr != nil {
				t.Fatal(gerr)
			}
			c := wantCond(t, &got, CondResolved, metav1.ConditionFalse, ReasonResolveFailed)
			if strings.Contains(c.Message, "secret-detail") {
				t.Errorf("message %q leaks the raw error", c.Message)
			}
			if errCount(tc.metric)-before != 1 {
				t.Errorf("metric %s must move once", tc.metric)
			}
			if clusterGrantsExist(t, ns) {
				t.Error("the cluster grants must be revoked while the policy cannot be read")
			}
		})
	}
}

// With the namespace gone or terminating the namespaced bindings go with it,
// but the cluster-scoped ones do not: they are revoked on their own.
func TestFailClosedWithTerminatingNamespaceRevokesClusterBindings(t *testing.T) {
	r, env, ns := grantedEnv(t)
	if err := k8s.Delete(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil { // stays Terminating: envtest has no namespace controller
		t.Fatal(err)
	}
	policyForShop(t, "b", env.Namespace, "stackyard-ceiling-other", allKinds()...) // conflict
	before := errCount("PolicyConflict")
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	wantCond(t, got, CondResolved, metav1.ConditionFalse, "PolicyConflict")
	if errCount("PolicyConflict")-before != 1 {
		t.Error("the PolicyConflict metric must move")
	}
	if clusterGrantsExist(t, ns) {
		t.Error("cluster bindings outlive a terminating namespace unless revoked")
	}
	if !exists(t, types.NamespacedName{Namespace: ns, Name: "stackyard-ceiling"}, &rbacv1.RoleBinding{}) {
		t.Error("the namespaced bindings of a terminating namespace are not touched")
	}
}

func TestFailClosedErrors(t *testing.T) {
	t.Run("EnsureGrants error propagates", func(t *testing.T) {
		r, env, _ := grantedEnv(t)
		r.Applier = &apply.Applier{Client: k8s, Reader: failReaderGet{k8s, func(o client.Object) bool { _, ok := o.(*rbacv1.ClusterRoleBinding); return ok }}, Config: testRest, Scheme: scheme}
		var cur v1.Environment
		if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &cur); err != nil {
			t.Fatal(err)
		}
		before := errCount("GrantsFailed")
		if err := r.failClosed(t.Context(), &cur); err == nil || !strings.Contains(err.Error(), "revoke grants") {
			t.Fatalf("err = %v, want the revoke failure", err)
		}
		if errCount("GrantsFailed")-before != 1 {
			t.Error("the GrantsFailed metric must move")
		}
	})
	t.Run("no namespace yet", func(t *testing.T) {
		r := &EnvironmentReconciler{Applier: &apply.Applier{}} // any call into the applier would fail
		if err := r.failClosed(t.Context(), &v1.Environment{}); err != nil {
			t.Fatalf("err = %v, want nothing to revoke", err)
		}
	})
}

// A failure to write the grant bindings stops the deploy before anything is applied.
func TestEnsureGrantsFailureStopsTheDeploy(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	r.Applier = &apply.Applier{Client: k8s, Reader: failReaderGet{k8s, func(o client.Object) bool { _, ok := o.(*rbacv1.RoleBinding); return ok }}, Config: testRest, Scheme: scheme}
	before := errCount("GrantsFailed")
	_, err := reconcileRaw(t, r, env)
	if err == nil {
		t.Fatal("want the grants error returned")
	}
	var got v1.Environment
	if gerr := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &got); gerr != nil {
		t.Fatal(gerr)
	}
	c := wantCond(t, &got, CondDeployed, metav1.ConditionFalse, ReasonGrantsFailed)
	if strings.Contains(c.Message, "secret-detail") {
		t.Errorf("message %q leaks the raw error", c.Message)
	}
	if errCount("GrantsFailed")-before != 1 {
		t.Error("the GrantsFailed metric must move")
	}
	if got.Status.AppliedRevision != "" || len(got.Status.Inventory) != 0 {
		t.Errorf("nothing may be applied after a grants failure: applied=%q inventory=%v", got.Status.AppliedRevision, got.Status.Inventory)
	}
	var deployments appsv1.DeploymentList
	if err := k8s.List(t.Context(), &deployments, client.InNamespace(got.Status.Namespace)); err != nil || len(deployments.Items) != 0 {
		t.Errorf("deployments = %v (%v), want none", deployments.Items, err)
	}
}

// listKindFails is a Client whose lists of the kinds match selects fail.
type listKindFails struct {
	client.Client
	match func(client.ObjectList) bool
}

func (f listKindFails) List(ctx context.Context, l client.ObjectList, opts ...client.ListOption) error {
	if f.match(l) {
		return errors.New("apiserver down")
	}
	return f.Client.List(ctx, l, opts...)
}

// The wake-up handlers lose their wake-up, not the work: a failed list is
// counted and logged, and the handler returns what it could.
func TestWatchHandlersSurviveListErrors(t *testing.T) {
	needEnv(t)
	policy := policyOf("p", []string{"team-a", "team-b"}, nil, "stackyard-ceiling-x", "Role")
	t.Run("ceiling: ChartPolicy list fails", func(t *testing.T) {
		r := &EnvironmentReconciler{Client: listKindFails{k8s, func(l client.ObjectList) bool { _, ok := l.(*v1.ChartPolicyList); return ok }}}
		before := errCount("CeilingWatchList")
		if got := r.envsForCeiling(t.Context(), &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "stackyard-ceiling-x"}}); len(got) != 0 {
			t.Errorf("requests = %v, want none", got)
		}
		if errCount("CeilingWatchList")-before != 1 {
			t.Error("the CeilingWatchList metric must move")
		}
	})
	t.Run("policy: Environment list fails in every namespace", func(t *testing.T) {
		r := &EnvironmentReconciler{Client: listKindFails{k8s, func(l client.ObjectList) bool { _, ok := l.(*v1.EnvironmentList); return ok }}}
		before := errCount("PolicyWatchList")
		if got := r.envsForPolicy(t.Context(), &policy); len(got) != 0 {
			t.Errorf("requests = %v, want none", got)
		}
		if errCount("PolicyWatchList")-before != 2 {
			t.Error("the PolicyWatchList metric must move once per namespace that failed")
		}
	})
	t.Run("policy: not a ChartPolicy", func(t *testing.T) {
		r := &EnvironmentReconciler{Client: k8s}
		if got := r.envsForPolicy(t.Context(), &corev1.Pod{}); got != nil {
			t.Errorf("requests = %v, want nil", got)
		}
	})
}

// A grant binding that belongs to someone else is polled, not retried hot, and named in the condition.
func TestGrantBindingConflictIsReported(t *testing.T) {
	rbacSetup(t)
	r, env := fixture(t, commitGood, nil)
	// Make the namespace first, so the binding the manager wants to write can be squatted.
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	ns := got.Status.Namespace
	policyForShop(t, "a", env.Namespace, "stackyard-ceiling-pods", "ServiceAccount", "Role", "ClusterRole")
	squatter := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: ns + "-rbac-writer"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "stackyard-ceiling-pods"},
	}
	if err := k8s.Create(t.Context(), squatter); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), squatter) })
	before := errCount("ClusterObjectConflict")
	res, err := reconcileRaw(t, r, env)
	if err != nil || res.RequeueAfter != pruneRetry {
		t.Fatalf("err = %v, requeue = %v, want nil and %v", err, res.RequeueAfter, pruneRetry)
	}
	if gerr := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), got); gerr != nil {
		t.Fatal(gerr)
	}
	c := wantCond(t, got, CondDeployed, metav1.ConditionFalse, ReasonClusterObjectConflict)
	if !strings.Contains(c.Message, ns+"-rbac-writer") {
		t.Errorf("message %q must name the binding", c.Message)
	}
	if errCount("ClusterObjectConflict")-before != 1 {
		t.Error("the ClusterObjectConflict metric must move")
	}
	var cur rbacv1.ClusterRoleBinding
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(squatter), &cur); err != nil || cur.Labels[apply.LabelEnvUID] != "" {
		t.Errorf("the binding was taken over or deleted: %v, %v", cur.Labels, err)
	}
}
