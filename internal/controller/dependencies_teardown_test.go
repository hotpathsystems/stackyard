package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/apply"
	"github.com/hotpathsystems/stackyard/internal/deps"
)

// classFixture is a fixture whose only dependency uses the class named name.
func classFixture(t *testing.T, name string, f *fakeProvider) (*EnvironmentReconciler, *v1.Environment) {
	t.Helper()
	r, env := fixture(t, commitGood, func(s *v1.System, _ *v1.Environment) {
		ensureClass(t, name, v1.DependencyTypePostgres)
		s.Spec.Dependencies = []v1.SystemDependency{{Name: "postgres", Type: v1.DependencyTypePostgres, DefaultClass: name, AllowedClasses: []string{name}}}
	})
	r.Providers = deps.Registry{v1.DependencyTypePostgres: f}
	return r, env
}

func freshEnv(t *testing.T, env *v1.Environment) *v1.Environment {
	t.Helper()
	var got v1.Environment
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &got); err != nil {
		t.Fatal(err)
	}
	return &got
}

// A class edited or deleted after provisioning must not redirect teardown.
func TestTeardownUsesTheRecordedClassNotTheCurrentOne(t *testing.T) {
	f := newFake()
	r, env := classFixture(t, "pg-recorded", f)
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	var class v1.DependencyClass
	if err := k8s.Get(t.Context(), types.NamespacedName{Name: "pg-recorded"}, &class); err != nil {
		t.Fatal(err)
	}
	class.Spec.Postgres.ClusterName = "moved-elsewhere"
	if err := k8s.Update(t.Context(), &class); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(t.Context(), &class); err != nil {
		t.Fatal(err)
	}
	deleteEnv(t, env)
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	if !envGone(t, env) {
		t.Fatal("teardown must not need the class")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.seen) != 1 || f.seen[0].Postgres == nil || f.seen[0].Postgres.ClusterName != "pg" {
		t.Errorf("Deprovision saw class %+v, want the original cluster %q", f.seen, "pg")
	}
}

func TestDeprovisionPendingPastTheTimeoutIsReported(t *testing.T) {
	f := newFake()
	r, env := classFixture(t, "pg-stuck", f)
	rec := record.NewFakeRecorder(10)
	r.Recorder = rec
	r.DependencyTimeout = time.Minute
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	f.set(func(f *fakeProvider) {
		f.deprovision = func(int, string) error {
			return fmt.Errorf("%w: Database sy-x is being deleted: cannot drop database", deps.ErrPending)
		}
	})
	deleteEnv(t, env)
	deleted := freshEnv(t, env).DeletionTimestamp.Time

	r.Now = func() time.Time { return deleted.Add(30 * time.Second) }
	if _, res, err := reconcileOnce(t, r, env); err != nil || res.RequeueAfter <= 0 {
		t.Fatalf("err = %v, requeue = %v", err, res.RequeueAfter)
	}
	c := condOf(freshEnv(t, env), CondDeprovisioned)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != "Deprovisioning" {
		t.Fatalf("within the timeout: Deprovisioned = %+v, want False/Deprovisioning", c)
	}

	r.Now = func() time.Time { return deleted.Add(2 * time.Minute) }
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	got := freshEnv(t, env)
	c = meta.FindStatusCondition(got.Status.Conditions, CondDeprovisioned)
	if c == nil || c.Reason != ReasonDependencyStuck || !strings.Contains(c.Message, "cannot drop database") || !strings.Contains(c.Message, AnnotationOrphan) {
		t.Fatalf("past the timeout: Deprovisioned = %+v, want DependencyStuck carrying CNPG's message and the override", c)
	}
	if envGone(t, env) {
		t.Error("a stuck dependency must keep the environment in teardown")
	}
	found := false
	for len(rec.Events) > 0 {
		found = found || strings.Contains(<-rec.Events, ReasonDependencyStuck)
	}
	if !found {
		t.Error("no DependencyStuck Event")
	}
}

func TestDeprovisionFailureSetsConditionWithoutLeakingDetail(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err        error
		reason     string
		wantDetail bool
	}{
		{"untyped", errors.New("dial tcp 10.1.2.3: password=hunter2"), "DeprovisionFailed", false},
		{"typed", deps.Errorf(v1.ReasonDependencyFailed, "dropping database sy_x: in use"), v1.ReasonDependencyFailed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			r, env := classFixture(t, "pg-fail-"+tc.name, f)
			if _, _, err := reconcileOnce(t, r, env); err != nil {
				t.Fatal(err)
			}
			f.set(func(f *fakeProvider) { f.deprovision = func(int, string) error { return tc.err } })
			deleteEnv(t, env)
			if _, _, err := reconcileOnce(t, r, env); err == nil {
				t.Fatal("want an error so the reconcile is retried")
			}
			c := condOf(freshEnv(t, env), CondDeprovisioned)
			if c == nil || c.Status != metav1.ConditionFalse || c.Reason != tc.reason {
				t.Fatalf("Deprovisioned = %+v, want False/%s", c, tc.reason)
			}
			if strings.Contains(c.Message, "hunter2") || strings.Contains(c.Message, "10.1.2.3") {
				t.Errorf("message leaks the error: %q", c.Message)
			}
			if tc.wantDetail && !strings.Contains(c.Message, "in use") {
				t.Errorf("message = %q, want the provider's own text", c.Message)
			}
		})
	}
}

func TestRemovedDependencyIsDeprovisionedAndPruned(t *testing.T) {
	f := newFake()
	r, env := classFixture(t, "pg-removed", f)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	ns := got.Status.Namespace
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "postgres-binding"}, &corev1.Secret{}); err != nil {
		t.Fatal(err)
	}

	var sys v1.System
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: env.Namespace, Name: "shop"}, &sys); err != nil {
		t.Fatal(err)
	}
	sys.Spec.Dependencies = nil
	if err := k8s.Update(t.Context(), &sys); err != nil {
		t.Fatal(err)
	}
	got, _, err = reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	if c := f.calls(); len(c) != 1 || c[0] != "postgres" {
		t.Errorf("Deprovision calls = %v, want the removed dependency torn down", c)
	}
	if len(got.Status.Dependencies) != 0 {
		t.Errorf("status.dependencies = %+v, want it pruned", got.Status.Dependencies)
	}
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "postgres-binding"}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Errorf("binding Secret must be deleted, Get err = %v", err)
	}
	wantCond(t, got, CondDependenciesReady, metav1.ConditionTrue, "NoDependencies")

	// Pending removal keeps the record and reports it.
	f2 := newFake()
	r2, env2 := classFixture(t, "pg-removed-pending", f2)
	if _, _, err := reconcileOnce(t, r2, env2); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: env2.Namespace, Name: "shop"}, &sys); err != nil {
		t.Fatal(err)
	}
	sys.Spec.Dependencies = nil
	if err := k8s.Update(t.Context(), &sys); err != nil {
		t.Fatal(err)
	}
	f2.set(func(f *fakeProvider) { f.deprovision = func(int, string) error { return deps.ErrPending } })
	got, res, err := reconcileOnce(t, r2, env2)
	if err != nil || res.RequeueAfter <= 0 || len(got.Status.Dependencies) != 1 {
		t.Fatalf("err = %v requeue = %v deps = %+v, want it kept while pending", err, res.RequeueAfter, got.Status.Dependencies)
	}
}

// depsFixture is an Environment whose System declares the named dependencies
// on one class, reconciled once so each is recorded (scoped) and provisioned.
func depsFixture(t *testing.T, class string, f *fakeProvider, names ...string) (*EnvironmentReconciler, *v1.Environment, *v1.Environment) {
	t.Helper()
	r, env := fixture(t, commitGood, func(s *v1.System, _ *v1.Environment) {
		ensureClass(t, class, v1.DependencyTypePostgres)
		for _, n := range names {
			s.Spec.Dependencies = append(s.Spec.Dependencies, v1.SystemDependency{Name: n, Type: v1.DependencyTypePostgres, DefaultClass: class, AllowedClasses: []string{class}})
		}
	})
	r.Providers = deps.Registry{v1.DependencyTypePostgres: f}
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	return r, env, got
}

// directClass makes a direct-mode class named name (admin Secret name).
func directClass(t *testing.T, name string) {
	t.Helper()
	c := &v1.DependencyClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.DependencyClassSpec{Type: v1.DependencyTypePostgres,
		Postgres: &v1.PostgresClassSpec{Connection: &v1.PostgresConnection{SecretName: name, SecretNamespace: "n"}, Egress: []v1.ExternalEgress{{CIDR: "10.0.0.0/8", Ports: []int32{5432}}}}}}
	if err := k8s.Create(t.Context(), c); client.IgnoreAlreadyExists(err) != nil {
		t.Fatal(err)
	}
}

// markLegacy rewrites the recorded dependencies as the previous release wrote them.
func markLegacy(t *testing.T, got *v1.Environment, names ...string) {
	t.Helper()
	for i, d := range got.Status.Dependencies {
		if slices.Contains(names, d.Name) {
			got.Status.Dependencies[i].ScopedNames = false
		}
	}
	if err := k8s.Status().Update(t.Context(), got); err != nil {
		t.Fatal(err)
	}
}

// keepDeps drops every dependency but the named ones from the System.
func keepDeps(t *testing.T, env *v1.Environment, names ...string) {
	t.Helper()
	var sys v1.System
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: env.Namespace, Name: "shop"}, &sys); err != nil {
		t.Fatal(err)
	}
	sys.Spec.Dependencies = slices.DeleteFunc(sys.Spec.Dependencies, func(d v1.SystemDependency) bool { return !slices.Contains(names, d.Name) })
	if err := k8s.Update(t.Context(), &sys); err != nil {
		t.Fatal(err)
	}
}

// recorded is name -> ScopedNames of the recorded dependencies.
func recorded(env *v1.Environment) map[string]bool {
	out := map[string]bool{}
	for _, d := range env.Status.Dependencies {
		out[d.Name] = d.ScopedNames
	}
	return out
}

type teardown struct {
	name   string
	legacy bool
}

// wantTeardowns checks the Deprovision calls so far: dependency and LegacyNames of each, in order.
func wantTeardowns(t *testing.T, f *fakeProvider, want ...teardown) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var got []teardown
	for i, n := range f.deprovisions {
		got = append(got, teardown{n, f.deprovLegacy[i]})
	}
	if !slices.Equal(got, want) {
		t.Errorf("Deprovision calls = %+v, want %+v", got, want)
	}
}

// Each dependency has its own database and role (scoped names), also on the
// same cluster or admin Secret: removing one tears down that one only.
func TestRemovedScopedDependencyIsTornDownAlone(t *testing.T) {
	for _, mode := range []string{"cluster", "direct"} {
		t.Run(mode, func(t *testing.T) {
			class := "pg-scoped-" + mode
			if mode == "direct" {
				directClass(t, class)
			}
			f := newFake()
			r, env, got := depsFixture(t, class, f, "db1", "db2")
			ns := got.Status.Namespace
			if f.legacy["db1"] || f.legacy["db2"] {
				t.Errorf("new dependencies provisioned with LegacyNames: %v", f.legacy)
			}
			keepDeps(t, env, "db1") // db2 goes
			got, _, err := reconcileOnce(t, r, env)
			if err != nil {
				t.Fatal(err)
			}
			wantTeardowns(t, f, teardown{"db2", false})
			if rec := recorded(got); len(rec) != 1 || !rec["db1"] {
				t.Errorf("recorded = %v, want only db1, still scoped", rec)
			}
			if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "db2-binding"}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
				t.Errorf("the removed dependency's binding Secret must be deleted, Get err = %v", err)
			}
			if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "db1-binding"}, &corev1.Secret{}); err != nil {
				t.Errorf("db1's binding Secret must stay: %v", err)
			}
			keepDeps(t, env)
			if _, _, err := reconcileOnce(t, r, env); err != nil {
				t.Fatal(err)
			}
			wantTeardowns(t, f, teardown{"db2", false}, teardown{"db1", false})
		})
	}
}

// An Environment recorded by the previous release has one database and role for
// all its dependencies on a target: removing one must not drop what the other uses.
func TestRemovedLegacyDependenciesSharingATargetAreNotDeprovisionedUntilTheLast(t *testing.T) {
	for _, mode := range []string{"cluster", "direct"} {
		t.Run(mode, func(t *testing.T) {
			class := "pg-legacy-" + mode
			if mode == "direct" {
				directClass(t, class)
			}
			f := newFake()
			r, env, got := depsFixture(t, class, f, "db1", "db2")
			markLegacy(t, got, "db1", "db2")
			keepDeps(t, env, "db1")
			if _, _, err := reconcileOnce(t, r, env); err != nil {
				t.Fatal(err)
			}
			wantTeardowns(t, f)
			keepDeps(t, env)
			if _, _, err := reconcileOnce(t, r, env); err != nil {
				t.Fatal(err)
			}
			wantTeardowns(t, f, teardown{"db1", true})
		})
	}
}

// A legacy dependency next to a scoped one (added after the upgrade) on the
// same target: removing either tears down that one only, with its own flag.
func TestMixedDependenciesAreTornDownOneByOne(t *testing.T) {
	for _, tc := range []struct {
		remove string
		want   teardown
	}{{"cache-db", teardown{"cache-db", false}}, {"db", teardown{"db", true}}} {
		t.Run(tc.remove, func(t *testing.T) {
			f := newFake()
			r, env, got := depsFixture(t, "pg-mixed", f, "db", "cache-db")
			markLegacy(t, got, "db")
			keep := "db"
			if tc.remove == "db" {
				keep = "cache-db"
			}
			keepDeps(t, env, keep)
			got, _, err := reconcileOnce(t, r, env)
			if err != nil {
				t.Fatal(err)
			}
			wantTeardowns(t, f, tc.want)
			if rec := recorded(got); len(rec) != 1 || rec[keep] != (keep == "cache-db") {
				t.Errorf("recorded = %v: the other dependency must keep its scheme", rec)
			}
		})
	}
}

// Deleting the Environment tears down every dependency with the flag it was recorded with.
func TestEnvironmentDeletionTearsDownEveryDependency(t *testing.T) {
	for _, tc := range []struct {
		name   string
		legacy []string
		want   []teardown
	}{
		{"scoped", nil, []teardown{{"cache-db", false}, {"db", false}}},
		{"mixed", []string{"db"}, []teardown{{"cache-db", false}, {"db", true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			r, env, got := depsFixture(t, "pg-delete-"+tc.name, f, "db", "cache-db")
			if tc.legacy != nil {
				markLegacy(t, got, tc.legacy...)
			}
			deleteEnv(t, env)
			if _, _, err := reconcileOnce(t, r, env); err != nil {
				t.Fatal(err)
			}
			if !envGone(t, env) {
				t.Fatal("the Environment must be gone")
			}
			wantTeardowns(t, f, tc.want...)
		})
	}
}

// A dependency keeps its scheme when its class is renamed on the same target:
// nothing is provisioned anew or dropped. Moved to another target it is a new
// dependency (scoped), and what the old one made is torn down under its old name.
func TestNamingSchemeSurvivesClassChanges(t *testing.T) {
	other := &v1.DependencyClass{ObjectMeta: metav1.ObjectMeta{Name: "pg-elsewhere"}, Spec: v1.DependencyClassSpec{Type: v1.DependencyTypePostgres,
		Postgres: &v1.PostgresClassSpec{ClusterName: "elsewhere", ClusterNamespace: "databases"}}}
	if err := k8s.Create(t.Context(), other); client.IgnoreAlreadyExists(err) != nil {
		t.Fatal(err)
	}
	ensureClass(t, "pg-renamed", v1.DependencyTypePostgres)
	for _, tc := range []struct {
		name        string
		legacy      bool
		to          string
		teardown    []teardown
		scopedAfter bool
		legacyAfter bool // LegacyNames the provider is called with afterwards
	}{
		{"legacy, same target", true, "pg-renamed", nil, false, true},
		{"scoped, same target", false, "pg-renamed", nil, true, false},
		{"legacy, other target", true, "pg-elsewhere", []teardown{{"db", true}}, true, false},
		{"scoped, other target", false, "pg-elsewhere", []teardown{{"db", false}}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			r, env, got := depsFixture(t, "pg-original", f, "db")
			if tc.legacy {
				markLegacy(t, got, "db")
			}
			var sys v1.System
			if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: env.Namespace, Name: "shop"}, &sys); err != nil {
				t.Fatal(err)
			}
			sys.Spec.Dependencies[0].DefaultClass, sys.Spec.Dependencies[0].AllowedClasses = tc.to, []string{tc.to}
			if err := k8s.Update(t.Context(), &sys); err != nil {
				t.Fatal(err)
			}
			got, _, err := reconcileOnce(t, r, env)
			if err != nil {
				t.Fatal(err)
			}
			wantTeardowns(t, f, tc.teardown...)
			if rec := recorded(got); len(rec) != 1 || rec["db"] != tc.scopedAfter || got.Status.Dependencies[0].ClassName != tc.to {
				t.Errorf("recorded = %+v, want db on %s with scopedNames %t", got.Status.Dependencies, tc.to, tc.scopedAfter)
			}
			if f.legacy["db"] != tc.legacyAfter {
				t.Errorf("provisioned with LegacyNames = %t, want %t", f.legacy["db"], tc.legacyAfter)
			}
		})
	}
}

// The CRD of an older release has no scopedNames: the API server prunes it on
// write, which would turn a scoped dependency into a legacy one.
func TestLostScopedNamesIsRefusedAndUndone(t *testing.T) {
	s := runtime.NewScheme()
	if err := v1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	env := &v1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "team"}}
	prune := func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
		for i := range obj.(*v1.Environment).Status.Dependencies {
			obj.(*v1.Environment).Status.Dependencies[i].ScopedNames = false
		}
		return c.SubResource(sub).Patch(ctx, obj, p, opts...)
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(env).WithStatusSubresource(env).WithInterceptorFuncs(interceptor.Funcs{SubResourcePatch: prune}).Build()
	r := &EnvironmentReconciler{Client: c}
	cur := freshFrom(t, c, env)
	orig := cur.DeepCopy()
	err := r.writeDependencies(t.Context(), cur, orig, []v1.ProvisionedDependency{{Name: "db", ClassName: "pg", ScopedNames: true}})
	if !errors.Is(err, errScopedNamesLost) || !strings.Contains(recordFailure(err), "upgrade the CRD") {
		t.Fatalf("err = %v, want errScopedNamesLost", err)
	}
	if got := freshFrom(t, c, env); len(got.Status.Dependencies) != 0 {
		t.Errorf("stored dependencies = %+v, want the write undone", got.Status.Dependencies)
	}
	if len(cur.Status.Dependencies) != 0 {
		t.Errorf("env.status.dependencies = %+v, want unchanged", cur.Status.Dependencies)
	}
}

func freshFrom(t *testing.T, c client.Client, env *v1.Environment) *v1.Environment {
	t.Helper()
	var got v1.Environment
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(env), &got); err != nil {
		t.Fatal(err)
	}
	return &got
}

func TestTargetOfDirectClassesIsPerAdminSecret(t *testing.T) {
	direct := func(ns, name string) v1.DependencyClassSpec {
		return v1.DependencyClassSpec{Type: v1.DependencyTypePostgres, Postgres: &v1.PostgresClassSpec{Connection: &v1.PostgresConnection{SecretName: name, SecretNamespace: ns}}}
	}
	cnpg := v1.DependencyClassSpec{Type: v1.DependencyTypePostgres, Postgres: &v1.PostgresClassSpec{ClusterName: "a", ClusterNamespace: "n"}}
	if target(direct("n", "a")) == target(direct("n", "b")) || target(direct("n", "a")) == target(direct("m", "a")) {
		t.Error("direct classes with different admin Secrets must have different targets")
	}
	if a, b := target(direct("n", "a")), target(direct("n", "a")); a != b {
		t.Error("the same admin Secret must be the same target")
	}
	if target(direct("n", "a")) == target(cnpg) {
		t.Error("direct and CNPG targets must differ")
	}
}

func TestTeardownWithoutProviderIsBlockedUntilOrphaned(t *testing.T) {
	f := newFake()
	r, env := classFixture(t, "pg-noprovider", f)
	rec := record.NewFakeRecorder(10)
	r.Recorder = rec
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	r.Providers = nil
	deleteEnv(t, env)
	_, res, err := reconcileOnce(t, r, env)
	if err != nil || res.RequeueAfter <= 0 || envGone(t, env) {
		t.Fatalf("err = %v requeue = %v: want a blocked teardown that keeps retrying", err, res.RequeueAfter)
	}
	c := condOf(freshEnv(t, env), CondDeprovisioned)
	if c == nil || c.Reason != "DeprovisionBlocked" || !strings.Contains(c.Message, AnnotationOrphan) {
		t.Fatalf("Deprovisioned = %+v", c)
	}

	cur := freshEnv(t, env)
	cur.Annotations = map[string]string{AnnotationOrphan: "true"}
	if err := k8s.Update(t.Context(), cur); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reconcileOnce(t, r, env); err != nil || !envGone(t, env) {
		t.Fatalf("orphan-on-delete must release the environment: %v", err)
	}
}

func TestOrphanEventListsOnlyWhatExists(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing []string
		want     string
	}{
		{"left", []string{"DatabaseRole databases/sy-x (database sy_x)"}, "dependency postgres (class pg-orphan-left): DatabaseRole databases/sy-x"},
		{"none", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			f.existing = tc.existing
			r, env := classFixture(t, "pg-orphan-"+tc.name, f)
			rec := record.NewFakeRecorder(10)
			r.Recorder = rec
			got, _, err := reconcileOnce(t, r, env)
			if err != nil {
				t.Fatal(err)
			}
			got.Annotations = map[string]string{AnnotationOrphan: "true"}
			if err := k8s.Update(t.Context(), got); err != nil {
				t.Fatal(err)
			}
			deleteEnv(t, env)
			if _, _, err := reconcileOnce(t, r, env); err != nil {
				t.Fatal(err)
			}
			ev := <-rec.Events
			if !strings.Contains(ev, "Orphaned") || !strings.Contains(ev, "Namespace/") {
				t.Fatalf("event = %q", ev)
			}
			if tc.want == "" && strings.Contains(ev, "dependency postgres") {
				t.Errorf("event names a dependency that left nothing behind: %q", ev)
			}
			if tc.want != "" && !strings.Contains(ev, tc.want) {
				t.Errorf("event = %q, want %q", ev, tc.want)
			}
			if len(f.calls()) != 0 {
				t.Error("orphan-on-delete must not deprovision")
			}
		})
	}
}

// A rotated source (an external Secret) reaches the binding Secret on the next
// reconcile, and the hash annotation changes with it.
func TestBindingRotationPropagates(t *testing.T) {
	f := newFake()
	r, env := withProvider(t, f)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Namespace: got.Status.Namespace, Name: "postgres-binding"}
	var s1 corev1.Secret
	if err := k8s.Get(t.Context(), key, &s1); err != nil {
		t.Fatal(err)
	}
	if want := apply.DataHash(f.data); s1.Annotations[apply.AnnotationSourceHash] != want {
		t.Errorf("annotation = %q, want %q", s1.Annotations[apply.AnnotationSourceHash], want)
	}

	f.set(func(f *fakeProvider) { f.data = map[string][]byte{"uri": []byte("postgres://u:rotated@h/db")} })
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	var s2 corev1.Secret
	if err := k8s.Get(t.Context(), key, &s2); err != nil {
		t.Fatal(err)
	}
	if string(s2.Data["uri"]) != "postgres://u:rotated@h/db" || s2.Annotations[apply.AnnotationSourceHash] == s1.Annotations[apply.AnnotationSourceHash] {
		t.Errorf("rotation did not propagate: %v %v", s2.Data, s2.Annotations)
	}
}

func TestDataHashIsStableAndSensitive(t *testing.T) {
	a := map[string][]byte{"a": []byte("1"), "b": []byte("2")}
	if apply.DataHash(a) != apply.DataHash(map[string][]byte{"b": []byte("2"), "a": []byte("1")}) {
		t.Error("hash must not depend on map order")
	}
	for name, other := range map[string]map[string][]byte{
		"value":     {"a": []byte("1"), "b": []byte("3")},
		"key":       {"a": []byte("1"), "c": []byte("2")},
		"boundary":  {"a": []byte("12"), "b": nil},
		"fewer":     {"a": []byte("1")},
		"swap keys": {"a": []byte("2"), "b": []byte("1")},
	} {
		if apply.DataHash(a) == apply.DataHash(other) {
			t.Errorf("hash must change with the %s", name)
		}
	}
}
