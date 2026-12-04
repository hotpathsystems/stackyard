package controller

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/deps"
)

// fakeProvider is a scripted deps.Provider.
type fakeProvider struct {
	mu           sync.Mutex
	preflightErr error
	provisionErr error
	ready        bool
	data         map[string][]byte
	egress       []networkingv1.NetworkPolicyEgressRule
	deprovisions []string                 // dependency names, in call order
	seen         []v1.DependencyClassSpec // class spec of each Deprovision call
	existing     []string
	deprovision  func(call int, dep string) error
	provisioned  map[string]bool // dependency name -> ScopedNames of its last Provision
	deprovScoped []bool          // ScopedNames of each Deprovision call
}

func (f *fakeProvider) set(fn func(*fakeProvider)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeProvider) Preflight(context.Context, v1.DependencyClass) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.preflightErr
}

func (f *fakeProvider) Provision(_ context.Context, req deps.Request) (map[string][]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.provisioned == nil {
		f.provisioned = map[string]bool{}
	}
	f.provisioned[req.Dep.Name] = req.ScopedNames
	if f.provisionErr != nil {
		return nil, f.provisionErr
	}
	if !f.ready {
		return nil, &deps.PendingError{Message: "database is being created"}
	}
	return f.data, nil
}

func (f *fakeProvider) Deprovision(_ context.Context, req deps.Request) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deprovisions = append(f.deprovisions, req.Dep.Name)
	f.seen = append(f.seen, req.Class.Spec)
	f.deprovScoped = append(f.deprovScoped, req.ScopedNames)
	if f.deprovision != nil {
		return f.deprovision(len(f.deprovisions), req.Dep.Name)
	}
	return nil
}

func (f *fakeProvider) Existing(context.Context, deps.Request) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.existing, nil
}

func (f *fakeProvider) Egress(v1.DependencyClass) []networkingv1.NetworkPolicyEgressRule {
	return f.egress
}

func (f *fakeProvider) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deprovisions...)
}

func newFake() *fakeProvider {
	return &fakeProvider{ready: true, data: map[string][]byte{"uri": []byte("postgres://u:p@h/db")}}
}

// withProvider is a fixture over a postgres dependency served by f.
func withProvider(t *testing.T, f *fakeProvider) (*EnvironmentReconciler, *v1.Environment) {
	t.Helper()
	r, env := fixture(t, commitGood, withDep(t, "pg-stub", ""))
	r.Providers = deps.Registry{v1.DependencyTypePostgres: f, v1.DependencyTypeExternal: f}
	return r, env
}

func TestProvisioningGatesDeploy(t *testing.T) {
	f := newFake()
	f.ready = false
	f.egress = []networkingv1.NetworkPolicyEgressRule{{Ports: []networkingv1.NetworkPolicyPort{{}}}}
	r, env := withProvider(t, f)

	got, res, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	c := wantCond(t, got, CondDependenciesReady, metav1.ConditionFalse, v1.ReasonDependencyProvisioning)
	if !strings.Contains(c.Message, "postgres: database is being created") {
		t.Errorf("message = %q", c.Message)
	}
	wantCond(t, got, CondReady, metav1.ConditionFalse, v1.ReasonDependencyProvisioning)
	wantCond(t, got, CondDeployed, metav1.ConditionUnknown, "Blocked")
	if res.RequeueAfter <= 0 {
		t.Error("a provisioning dependency must be polled with RequeueAfter")
	}
	if got.Status.Namespace != "" || got.Status.AppliedRevision != "" {
		t.Errorf("nothing may be deployed before the dependency is ready: ns=%q applied=%q", got.Status.Namespace, got.Status.AppliedRevision)
	}
	if got.Status.DesiredRevision != "" {
		t.Errorf("no Revision before the dependencies are ready, got %q", got.Status.DesiredRevision)
	}
	// What was provisioned is recorded before the provider is called, so teardown knows.
	if d := got.Status.Dependencies; len(d) != 1 || d[0].Name != "postgres" || d[0].ClassName != "pg-stub" || d[0].Class.Postgres == nil || d[0].Class.Postgres.ClusterName != "pg" {
		t.Errorf("status.dependencies = %+v", d)
	}

	f.set(func(f *fakeProvider) { f.ready = true })
	got, _, err = reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	wantCond(t, got, CondDependenciesReady, metav1.ConditionTrue, "Provisioned")
	wantCond(t, got, CondDeployed, metav1.ConditionTrue, "Applied")

	// The binding Secret is in the environment namespace, written by the environment's own ServiceAccount.
	var sec corev1.Secret
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: got.Status.Namespace, Name: "postgres-binding"}, &sec); err != nil {
		t.Fatal(err)
	}
	if string(sec.Data["uri"]) != "postgres://u:p@h/db" {
		t.Errorf("binding data = %v", sec.Data)
	}
	if sec.Labels["stackyard.dev/environment-uid"] != string(got.UID) {
		t.Errorf("binding labels = %v", sec.Labels)
	}
	for _, mf := range sec.ManagedFields {
		if mf.Manager == "stackyard" {
			goto owned
		}
	}
	t.Error("binding Secret is not owned by field manager stackyard")
owned:
	var np networkingv1.NetworkPolicy
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: got.Status.Namespace, Name: "allow-dependencies"}, &np); err != nil {
		t.Fatal(err)
	}
	if len(np.Spec.Egress) != 1 {
		t.Errorf("allow-dependencies egress = %+v, want the provider's rule", np.Spec.Egress)
	}
	// No inventory entry: chart pruning must never delete the binding.
	for _, ref := range got.Status.Inventory {
		if ref.Kind == "Secret" {
			t.Errorf("binding Secret leaked into the inventory: %+v", ref)
		}
	}
}

func TestDependencyFailureReasons(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*fakeProvider)
		reason string
		kind   string // requeue | retry
	}{
		{"operator missing", func(f *fakeProvider) { f.preflightErr = deps.Errorf(v1.ReasonOperatorMissing, "CNPG not installed") }, "OperatorMissing", "requeue"},
		{"capacity", func(f *fakeProvider) { f.provisionErr = deps.Errorf(v1.ReasonCapacityExceeded, "full") }, "CapacityExceeded", "requeue"},
		{"failed", func(f *fakeProvider) { f.provisionErr = deps.Errorf(v1.ReasonDependencyFailed, "timed out") }, "DependencyFailed", "requeue"},
		{"untyped error", func(f *fakeProvider) { f.provisionErr = errors.New("dial tcp 10.0.0.1: secret-host") }, "DependencyFailed", "retry"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			tc.mutate(f)
			r, env := withProvider(t, f)
			got, res, err := reconcileOnce(t, r, env)
			switch tc.kind {
			case "requeue":
				if err != nil || res.RequeueAfter <= 0 {
					t.Fatalf("err = %v, requeue = %v, want a slow requeue, not a hot retry", err, res.RequeueAfter)
				}
			case "retry":
				if err == nil || isTerminal(err) {
					t.Fatalf("err = %v, want a retryable error", err)
				}
			}
			c := wantCond(t, got, CondDependenciesReady, metav1.ConditionFalse, tc.reason)
			wantCond(t, got, CondReady, metav1.ConditionFalse, tc.reason)
			if strings.Contains(c.Message, "secret-host") {
				t.Errorf("an untyped error leaked into the condition: %q", c.Message)
			}
			if got.Status.Namespace != "" {
				t.Errorf("namespace %q created for an environment whose dependency failed", got.Status.Namespace)
			}
		})
	}
}

func TestNoProviderForClassType(t *testing.T) {
	r, env := withProvider(t, newFake())
	r.Providers = nil
	got, res, err := reconcileOnce(t, r, env)
	if err != nil || res.RequeueAfter <= 0 {
		t.Fatalf("err = %v, requeue = %v", err, res.RequeueAfter)
	}
	c := wantCond(t, got, CondDependenciesReady, metav1.ConditionFalse, v1.ReasonDependencyFailed)
	if !strings.Contains(c.Message, "no provider") {
		t.Errorf("message = %q", c.Message)
	}
}

// DependenciesReady is re-evaluated every reconcile, not latched.
func TestDependenciesReadyIsReevaluated(t *testing.T) {
	f := newFake()
	r, env := withProvider(t, f)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	wantCond(t, got, CondDependenciesReady, metav1.ConditionTrue, "Provisioned")

	f.set(func(f *fakeProvider) { f.preflightErr = deps.Errorf(v1.ReasonOperatorMissing, "operator removed") })
	got, _, _ = reconcileOnce(t, r, env)
	wantCond(t, got, CondDependenciesReady, metav1.ConditionFalse, "OperatorMissing")
	wantCond(t, got, CondReady, metav1.ConditionFalse, "OperatorMissing")

	f.set(func(f *fakeProvider) { f.preflightErr = nil })
	got, _, _ = reconcileOnce(t, r, env)
	wantCond(t, got, CondDependenciesReady, metav1.ConditionTrue, "Provisioned")
	wantCond(t, got, CondDeployed, metav1.ConditionTrue, "Applied")
}

// A transient dependency fault on a running environment must not make the
// next reconcile re-fetch, re-render and re-apply an unchanged revision.
func TestDependencyFlapDoesNotRefetchTheChart(t *testing.T) {
	f := newFake()
	r, env := withProvider(t, f)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	wantCond(t, got, CondDeployed, metav1.ConditionTrue, "Applied")
	applied := got.Status.AppliedRevision
	if applied == "" {
		t.Fatal("not applied")
	}
	before := charts.fetches(commitGood)

	f.set(func(f *fakeProvider) { f.preflightErr = deps.Errorf(v1.ReasonOperatorMissing, "operator restarting") })
	got, _, _ = reconcileOnce(t, r, env)
	wantCond(t, got, CondDependenciesReady, metav1.ConditionFalse, "OperatorMissing")
	wantCond(t, got, CondDeployed, metav1.ConditionUnknown, "Blocked")

	f.set(func(f *fakeProvider) { f.preflightErr = nil })
	got, _, err = reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	wantCond(t, got, CondDependenciesReady, metav1.ConditionTrue, "Provisioned")
	// Deployed is restored without applying anything.
	wantCond(t, got, CondDeployed, metav1.ConditionTrue, "Applied")
	if got.Status.AppliedRevision != applied {
		t.Errorf("appliedRevision = %q, want it unchanged (%q)", got.Status.AppliedRevision, applied)
	}
	if after := charts.fetches(commitGood); after != before {
		t.Errorf("chart fetched %d times during the flap, want 0", after-before)
	}
}

func TestEnvironmentWithoutDependenciesGetsEmptyDependencyPolicy(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	var np networkingv1.NetworkPolicy
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: got.Status.Namespace, Name: "allow-dependencies"}, &np); err != nil {
		t.Fatal(err)
	}
	if len(np.Spec.Egress) != 0 {
		t.Errorf("egress = %+v, want none", np.Spec.Egress)
	}
}

func deleteEnv(t *testing.T, env *v1.Environment) {
	t.Helper()
	if err := k8s.Delete(t.Context(), env); err != nil {
		t.Fatal(err)
	}
}

func envGone(t *testing.T, env *v1.Environment) bool {
	t.Helper()
	err := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &v1.Environment{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return apierrors.IsNotFound(err)
}

func TestTeardownDeprovisionsBeforeNamespace(t *testing.T) {
	f := newFake()
	r, env := withProvider(t, f)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	ns := got.Status.Namespace
	deleteEnv(t, env)

	// Deprovisioning is still pending: the namespace must be left alone.
	f.set(func(f *fakeProvider) { f.deprovision = func(int, string) error { return deps.ErrPending } })
	_, res, err := reconcileOnce(t, r, env)
	if err != nil || res.RequeueAfter <= 0 {
		t.Fatalf("err = %v, requeue = %v, want a requeue while pending", err, res.RequeueAfter)
	}
	var n corev1.Namespace
	if err := k8s.Get(t.Context(), types.NamespacedName{Name: ns}, &n); err != nil || !n.DeletionTimestamp.IsZero() {
		t.Fatalf("namespace deleted before dependencies were gone: err=%v", err)
	}
	if envGone(t, env) {
		t.Fatal("finalizer released while deprovisioning was pending")
	}

	f.set(func(f *fakeProvider) { f.deprovision = nil })
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Get(t.Context(), types.NamespacedName{Name: ns}, &n); err != nil || n.DeletionTimestamp.IsZero() {
		t.Errorf("namespace deletion not requested once dependencies were gone: err=%v", err)
	}
	if !envGone(t, env) {
		t.Error("finalizer must be released")
	}
}

// A crash (or error) halfway through deprovisioning is recovered: the next
// reconcile starts from the top, every step being idempotent.
func TestTeardownResumesAfterCrashMidDeprovision(t *testing.T) {
	f := newFake()
	r, env := fixture(t, commitGood, func(s *v1.System, e *v1.Environment) {
		withDep(t, "pg-stub", "")(s, e)
		s.Spec.Dependencies = append(s.Spec.Dependencies, v1.SystemDependency{
			Name: "cache", Type: v1.DependencyTypeExternal, DefaultClass: "ext-stub", AllowedClasses: []string{"ext-stub"},
		})
	})
	r.Providers = deps.Registry{v1.DependencyTypePostgres: f, v1.DependencyTypeExternal: f}
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	wantCond(t, got, CondDependenciesReady, metav1.ConditionTrue, "Provisioned")
	deleteEnv(t, env)

	// Dependencies are deprovisioned in name order: cache succeeds, postgres blows up.
	f.set(func(f *fakeProvider) {
		f.deprovision = func(_ int, dep string) error {
			if dep == "postgres" {
				return errors.New("connection reset")
			}
			return nil
		}
	})
	if _, _, err := reconcileOnce(t, r, env); err == nil || isTerminal(err) {
		t.Fatalf("err = %v, want a retryable error", err)
	}
	if envGone(t, env) {
		t.Fatal("finalizer released after a failed deprovision")
	}
	if err := k8s.Get(t.Context(), types.NamespacedName{Name: got.Status.Namespace}, &corev1.Namespace{}); err != nil {
		t.Fatal(err)
	}

	// "Restart": a fresh reconciler, no memory of the first attempt.
	f.set(func(f *fakeProvider) { f.deprovision = nil })
	r2 := reconciler()
	r2.Providers = r.Providers
	if _, _, err := reconcileOnce(t, r2, env); err != nil {
		t.Fatal(err)
	}
	if !envGone(t, env) {
		t.Fatal("teardown did not complete after the retry")
	}
	if c := f.calls(); len(c) != 4 || c[0] != "cache" || c[1] != "postgres" || c[2] != "cache" || c[3] != "postgres" {
		t.Errorf("deprovision calls = %v, want every dependency attempted again on resume", c)
	}
}

// Deleting the team namespace deletes the System and the Revisions while the
// Environment waits on its finalizer: teardown must need neither.
func TestTeardownWorksWithoutSystemOrRevisions(t *testing.T) {
	f := newFake()
	r, env := withProvider(t, f)
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(t.Context(), &v1.System{ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: env.Namespace}}); err != nil {
		t.Fatal(err)
	}
	if err := k8s.DeleteAllOf(t.Context(), &v1.EnvironmentRevision{}, client.InNamespace(env.Namespace)); err != nil {
		t.Fatal(err)
	}
	deleteEnv(t, env)
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	if c := f.calls(); len(c) != 1 || c[0] != "postgres" {
		t.Errorf("deprovision calls = %v", c)
	}
	if !envGone(t, env) {
		t.Error("environment not released")
	}
}

func TestRBACPropagating(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	ns := got.Status.Namespace
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "x", errors.New("no"))

	var n corev1.Namespace
	if err := k8s.Get(t.Context(), types.NamespacedName{Name: ns}, &n); err != nil {
		t.Fatal(err)
	}
	created := n.CreationTimestamp.Time
	for _, tc := range []struct {
		name string
		now  time.Time
		err  error
		want bool
	}{
		{"forbidden on a fresh namespace", created.Add(rbacGrace - time.Second), forbidden, true},
		{"forbidden long after creation is a real denial", created.Add(rbacGrace + time.Second), forbidden, false},
		{"other errors are not retried here", created.Add(time.Second), errors.New("boom"), false},
		{"namespace missing", created.Add(time.Second), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r.Now = func() time.Time { return tc.now }
			e := got.DeepCopy()
			res, ok := r.rbacPropagating(t.Context(), e, ns, tc.err)
			if ok != tc.want {
				t.Fatalf("ok = %t, want %t", ok, tc.want)
			}
			if ok {
				c := wantCond(t, e, CondDeployed, metav1.ConditionFalse, "RBACPropagating")
				if !strings.Contains(c.Message, "no") || !strings.Contains(c.Message, "forbidden") {
					t.Errorf("message = %q, want the original Forbidden text", c.Message)
				}
				if res.RequeueAfter != rbacRetry {
					t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, rbacRetry)
				}
			}
		})
	}
}

type noticeProvider struct {
	*fakeProvider
	note string
}

func (n noticeProvider) Notice(deps.Request) string { return n.note }

// A provider's notice rides along with the ready message, once however many
// dependencies repeat it; a provider without notices changes nothing.
func TestProviderNoticeIsShownOnceWithTheReadyMessage(t *testing.T) {
	f := newFake()
	r, env := fixture(t, commitGood, func(s *v1.System, _ *v1.Environment) {
		ensureClass(t, "pg-notice", v1.DependencyTypePostgres)
		dep := func(name string) v1.SystemDependency {
			return v1.SystemDependency{Name: name, Type: v1.DependencyTypePostgres, DefaultClass: "pg-notice", AllowedClasses: []string{"pg-notice"}}
		}
		s.Spec.Dependencies = []v1.SystemDependency{dep("db1"), dep("db2")}
	})
	r.Providers = deps.Registry{v1.DependencyTypePostgres: noticeProvider{f, "PUBLIC can still CONNECT"}}
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	c := wantCond(t, got, CondDependenciesReady, metav1.ConditionTrue, "Provisioned")
	if n := strings.Count(c.Message, "PUBLIC can still CONNECT"); n != 1 || !strings.HasPrefix(c.Message, "all dependencies are provisioned and bound") {
		t.Errorf("message = %q, want the notice exactly once after the usual text", c.Message)
	}
}
