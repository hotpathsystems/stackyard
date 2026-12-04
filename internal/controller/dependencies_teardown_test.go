package controller

import (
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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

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

// Two dependencies of one System on the same cluster each have their own
// database and role (scoped names): removing one tears down that one only. A
// legacy Environment (records without scoped names) has one database and role
// for all of them: removing one must not drop what the other uses.
func testSharedTarget(t *testing.T, class string, legacy bool) { //nolint:thelper // a shared test body: failures should point here
	f := newFake()
	r, env := fixture(t, commitGood, func(s *v1.System, _ *v1.Environment) {
		ensureClass(t, class, v1.DependencyTypePostgres)
		dep := func(name string) v1.SystemDependency {
			return v1.SystemDependency{Name: name, Type: v1.DependencyTypePostgres, DefaultClass: class, AllowedClasses: []string{class}}
		}
		s.Spec.Dependencies = []v1.SystemDependency{dep("db1"), dep("db2")}
	})
	r.Providers = deps.Registry{v1.DependencyTypePostgres: f}
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	if !f.provisioned["db1"] || !f.provisioned["db2"] {
		t.Errorf("new dependencies provisioned with ScopedNames = %v, want both true", f.provisioned)
	}
	if legacy { // what the previous release recorded
		for i := range got.Status.Dependencies {
			got.Status.Dependencies[i].ScopedNames = false
		}
		if err := k8s.Status().Update(t.Context(), got); err != nil {
			t.Fatal(err)
		}
	}
	ns := got.Status.Namespace
	var sys v1.System
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: env.Namespace, Name: "shop"}, &sys); err != nil {
		t.Fatal(err)
	}
	sys.Spec.Dependencies = sys.Spec.Dependencies[:1] // db2 goes
	if err := k8s.Update(t.Context(), &sys); err != nil {
		t.Fatal(err)
	}
	got, _, err = reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	if c := f.calls(); legacy && len(c) != 0 || !legacy && (len(c) != 1 || c[0] != "db2") {
		t.Errorf("Deprovision calls = %v (legacy %t)", c, legacy)
	}
	if !legacy && f.deprovScoped[0] != true {
		t.Error("Deprovision was not told the dependency has scoped names")
	}
	if len(got.Status.Dependencies) != 1 || got.Status.Dependencies[0].Name != "db1" {
		t.Errorf("status.dependencies = %+v, want only db1", got.Status.Dependencies)
	}
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "db2-binding"}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Errorf("the removed dependency's binding Secret must still be deleted, Get err = %v", err)
	}
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "db1-binding"}, &corev1.Secret{}); err != nil {
		t.Errorf("db1's binding Secret must stay: %v", err)
	}
	if got.Status.Dependencies[0].ScopedNames == legacy {
		t.Errorf("db1 ScopedNames = %t, want it unchanged (%t)", got.Status.Dependencies[0].ScopedNames, !legacy)
	}

	// The last one is torn down when it goes too.
	sys.Spec.Dependencies = nil
	if err := k8s.Update(t.Context(), &sys); err != nil {
		t.Fatal(err)
	}
	if _, _, err = reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	want := []string{"db2", "db1"}
	if legacy {
		want = []string{"db1"}
	}
	if c := f.calls(); !slices.Equal(c, want) {
		t.Errorf("Deprovision calls = %v, want %v", c, want)
	}
}

// An Environment recorded by the previous release keeps its dependency's names
// when the System gains a second dependency; only the new one is scoped.
func TestLegacyDependencyKeepsItsNamesWhenAnotherIsAdded(t *testing.T) {
	f := newFake()
	r, env := fixture(t, commitGood, func(s *v1.System, _ *v1.Environment) {
		ensureClass(t, "pg-upgrade", v1.DependencyTypePostgres)
		s.Spec.Dependencies = []v1.SystemDependency{{Name: "db", Type: v1.DependencyTypePostgres, DefaultClass: "pg-upgrade", AllowedClasses: []string{"pg-upgrade"}}}
	})
	r.Providers = deps.Registry{v1.DependencyTypePostgres: f}
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	got.Status.Dependencies[0].ScopedNames = false // as the previous release recorded it
	if err := k8s.Status().Update(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	var sys v1.System
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: env.Namespace, Name: "shop"}, &sys); err != nil {
		t.Fatal(err)
	}
	sys.Spec.Dependencies = append([]v1.SystemDependency{{Name: "cache-db", Type: v1.DependencyTypePostgres, DefaultClass: "pg-upgrade", AllowedClasses: []string{"pg-upgrade"}}}, sys.Spec.Dependencies...)
	if err := k8s.Update(t.Context(), &sys); err != nil {
		t.Fatal(err)
	}
	got, _, err = reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	if f.provisioned["db"] || !f.provisioned["cache-db"] {
		t.Errorf("ScopedNames = %v, want db (existing) false and cache-db (new) true", f.provisioned)
	}
	scoped := map[string]bool{}
	for _, d := range got.Status.Dependencies {
		scoped[d.Name] = d.ScopedNames
	}
	if len(scoped) != 2 || scoped["db"] || !scoped["cache-db"] {
		t.Errorf("recorded ScopedNames = %v", scoped)
	}
	if len(f.calls()) != 0 {
		t.Errorf("Deprovision calls = %v, want none", f.calls())
	}
}

func TestRemovedDependencyOnASharedClusterIsTornDownAlone(t *testing.T) {
	testSharedTarget(t, "pg-shared", false)
}

func TestRemovedLegacyDependencySharingATargetIsNotDeprovisioned(t *testing.T) {
	testSharedTarget(t, "pg-shared-legacy", true)
}

// Direct mode shares by admin Secret, not by cluster.
func TestRemovedDependencyOnASharedDirectTargetIsTornDownAlone(t *testing.T) {
	needEnv(t)
	c := &v1.DependencyClass{ObjectMeta: metav1.ObjectMeta{Name: "pg-direct-shared"}, Spec: v1.DependencyClassSpec{Type: v1.DependencyTypePostgres,
		Postgres: &v1.PostgresClassSpec{Connection: &v1.PostgresConnection{SecretName: "admin", SecretNamespace: "n"}, Egress: []v1.ExternalEgress{{CIDR: "10.0.0.0/8", Ports: []int32{5432}}}}}}
	if err := k8s.Create(t.Context(), c); client.IgnoreAlreadyExists(err) != nil {
		t.Fatal(err)
	}
	testSharedTarget(t, "pg-direct-shared", false)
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
