package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/apply"
	"github.com/hotpathsystems/stackyard/internal/deps"
)

func (l *lc) reconcileErr(name string) (ctrl.Result, error) {
	l.t.Helper()
	return l.r.Reconcile(l.t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "team", Name: name}})
}

func (l *lc) exists(name string) bool {
	l.t.Helper()
	err := l.c.Get(l.t.Context(), types.NamespacedName{Namespace: "team", Name: name}, &v1.Environment{})
	if err != nil && !apierrors.IsNotFound(err) {
		l.t.Fatal(err)
	}
	return err == nil
}

// expireFixture is a ttl environment that has been anchored and then expired.
func expireFixture(t *testing.T) *lc {
	t.Helper()
	l := newLC(t, ttlEnv(time.Hour))
	l.reconcile("alice")
	l.now = t0.Add(time.Hour)
	return l
}

// A write that lands between expire's status patch and its delete bumps the
// resourceVersion: the delete must be refused, the object survives, and the
// next pass (which sees the fresh state) decides again.
func TestExpireConflictRequeuesAndTheObjectSurvives(t *testing.T) {
	l := expireFixture(t)
	before := errCount("ExpireConflict")
	l.afterStatusPatch = func() {
		l.update("alice", func(e *v1.Environment) { e.Labels = map[string]string{"unrelated": "bump"} })
	}
	res, err := l.reconcileErr("alice")
	if err != nil || res.RequeueAfter != time.Second {
		t.Fatalf("res = %+v, err = %v, want a 1s requeue", res, err)
	}
	if !l.get("alice").DeletionTimestamp.IsZero() {
		t.Fatal("deleted despite the resourceVersion precondition")
	}
	if got := errCount("ExpireConflict") - before; got != 1 {
		t.Errorf("ExpireConflict moved by %v, want 1", got)
	}
	// Still expired and nothing intervened: the retry deletes it.
	l.reconcile("alice")
	if l.get("alice").DeletionTimestamp.IsZero() {
		t.Error("the retry did not delete the expired environment")
	}
}

func TestExpireErrorPaths(t *testing.T) {
	for _, tc := range []struct {
		name    string
		metric  string
		wantErr string
		breakIt func(l *lc)
	}{
		{"fresh read fails", "ExpireGet", "get environment", func(l *lc) {
			l.hr.fail = func(o client.Object) error {
				if _, ok := o.(*v1.Environment); ok {
					return errors.New("apiserver down")
				}
				return nil
			}
		}},
		{"status patch fails", "StatusPatch", "patch status", func(l *lc) { l.patchErr = errors.New("apiserver down") }},
		{"delete fails", "ExpireDelete", "delete expired environment", func(l *lc) {
			l.deleteHook = func(client.WithWatch, client.Object) error { return errors.New("apiserver down") }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := expireFixture(t)
			tc.breakIt(l)
			before := errCount(tc.metric)
			_, err := l.reconcileErr("alice")
			if err == nil || isTerminal(err) || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want a retryable error containing %q", err, tc.wantErr)
			}
			if got := errCount(tc.metric) - before; got != 1 {
				t.Errorf("%s moved by %v, want 1", tc.metric, got)
			}
			if !l.get("alice").DeletionTimestamp.IsZero() && tc.name != "delete fails" {
				t.Error("deleted although the step before the delete failed")
			}
		})
	}
}

// deletingEnv is an Environment being deleted that still has the stackyard finalizer.
func deletingEnv(name string) *v1.Environment {
	return envObj(name, func(e *v1.Environment) {
		now := metav1.NewTime(t0)
		e.DeletionTimestamp = &now
		e.Finalizers = []string{Finalizer}
	})
}

func nsFor(env *v1.Environment, uid string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: apply.NamespaceName(env.UID, env.Name), Labels: map[string]string{apply.LabelEnvUID: uid},
	}}
}

func TestTeardownNamespaceFailures(t *testing.T) {
	t.Run("delete failure keeps the finalizer", func(t *testing.T) {
		env := deletingEnv("alice")
		l := newLC(t, env, nsFor(env, string(env.UID)))
		l.r.Applier = &apply.Applier{Client: l.c, Reader: l.c}
		l.deleteHook = func(client.WithWatch, client.Object) error { return errors.New("apiserver down") }
		before := errCount("NamespaceDelete")
		_, err := l.reconcileErr("alice")
		if err == nil || !strings.Contains(err.Error(), "delete namespace") {
			t.Fatalf("err = %v, want the delete failure", err)
		}
		if !l.exists("alice") {
			t.Fatal("the Environment was released although its namespace could not be deleted")
		}
		if got := errCount("NamespaceDelete") - before; got != 1 {
			t.Errorf("NamespaceDelete moved by %v, want 1", got)
		}
	})

	t.Run("a different namespace under the name on re-read releases the finalizer", func(t *testing.T) {
		env := deletingEnv("alice")
		l := newLC(t, env, nsFor(env, string(env.UID)))
		l.r.Applier = &apply.Applier{Client: l.c, Reader: l.c}
		// Our namespace goes, and someone else's takes the name before the re-read.
		l.deleteHook = func(c client.WithWatch, obj client.Object) error {
			if err := c.Delete(t.Context(), obj); err != nil {
				return err
			}
			return c.Create(t.Context(), nsFor(env, "another-environment"))
		}
		if _, err := l.reconcileErr("alice"); err != nil {
			t.Fatal(err)
		}
		if l.exists("alice") {
			t.Error("finalizer not released: the namespace now under the name is not ours")
		}
		var ns corev1.Namespace
		if err := l.c.Get(t.Context(), types.NamespacedName{Name: nsFor(env, "").Name}, &ns); err != nil || ns.Labels[apply.LabelEnvUID] != "another-environment" {
			t.Errorf("the other environment's namespace must be left alone: %v %v", ns.Labels, err)
		}
	})

	for _, failOn := range []int{1, 2} {
		t.Run("namespace get error on read "+string(rune('0'+failOn)), func(t *testing.T) {
			env := deletingEnv("alice")
			l := newLC(t, env, nsFor(env, string(env.UID)))
			l.r.Applier = &apply.Applier{Client: l.c, Reader: l.c}
			reads := 0
			l.hr.fail = func(o client.Object) error {
				if _, ok := o.(*corev1.Namespace); !ok {
					return nil
				}
				reads++
				if reads == failOn {
					return errors.New("apiserver down")
				}
				return nil
			}
			before := errCount("NamespaceGet")
			_, err := l.reconcileErr("alice")
			if err == nil || isTerminal(err) || !strings.Contains(err.Error(), "get namespace") {
				t.Fatalf("err = %v, want a retryable get error", err)
			}
			if !l.exists("alice") {
				t.Error("finalizer released although the namespace state is unknown")
			}
			if got := errCount("NamespaceGet") - before; got != 1 {
				t.Errorf("NamespaceGet moved by %v, want 1", got)
			}
		})
	}
}

// A finalizer removal that finds the object already gone is success, not an error.
func TestReleaseTreatsNotFoundAsSuccess(t *testing.T) {
	notFound := apierrors.NewNotFound(schema.GroupResource{Group: "stackyard.dev", Resource: "environments"}, "alice")
	for _, tc := range []struct {
		name    string
		err     error
		wantErr bool
		moved   float64
	}{
		{"object already gone", notFound, false, 0},
		{"real failure", errors.New("apiserver down"), true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLC(t, deletingEnv("alice"))
			l.r.Applier = &apply.Applier{Client: l.c, Reader: l.c}
			l.updateErr = func(client.Object) error { return tc.err }
			before := errCount("Finalizer")
			_, err := l.reconcileErr("alice")
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %t", err, tc.wantErr)
			}
			if got := errCount("Finalizer") - before; got != tc.moved {
				t.Errorf("Finalizer errors moved by %v, want %v", got, tc.moved)
			}
		})
	}
}

// pruneFixture is an Environment that recorded a dependency the System no longer asks for.
func pruneFixture(t *testing.T, f *fakeProvider, ns string) (*lc, *v1.Environment) {
	t.Helper()
	rec := v1.ProvisionedDependency{Name: "postgres", ClassName: "old", Class: v1.DependencyClassSpec{
		Type: v1.DependencyTypePostgres, Postgres: &v1.PostgresClassSpec{ClusterName: "pg", ClusterNamespace: "db"},
	}}
	l := newLC(t, envObj("alice", func(e *v1.Environment) {
		e.Status.Dependencies = []v1.ProvisionedDependency{rec}
		e.Status.Namespace = ns
	}))
	l.r.Providers = deps.Registry{v1.DependencyTypePostgres: f}
	env := l.get("alice")
	return l, env
}

func TestPruneDependenciesFailureModes(t *testing.T) {
	t.Run("no provider for the old class", func(t *testing.T) {
		l, env := pruneFixture(t, newFake(), "")
		l.r.Providers = nil
		res, err := l.r.pruneDependencies(t.Context(), env, env.DeepCopy(), nil)
		if err != nil || res == nil || res.RequeueAfter != depRetry {
			t.Fatalf("res = %+v, err = %v, want a slow requeue", res, err)
		}
		c := wantCond(t, env, CondDependenciesReady, metav1.ConditionFalse, v1.ReasonDependencyFailed)
		if !strings.Contains(c.Message, "no provider") || len(env.Status.Dependencies) != 1 {
			t.Errorf("message = %q, deps = %+v: the record must stay", c.Message, env.Status.Dependencies)
		}
	})

	t.Run("deprovision pending keeps the record", func(t *testing.T) {
		f := newFake()
		f.set(func(f *fakeProvider) { f.deprovision = func(int, string) error { return deps.ErrPending } })
		l, env := pruneFixture(t, f, "")
		res, err := l.r.pruneDependencies(t.Context(), env, env.DeepCopy(), nil)
		if err != nil || res == nil || res.RequeueAfter != provisionPoll {
			t.Fatalf("res = %+v, err = %v, want a poll", res, err)
		}
		wantCond(t, env, CondDependenciesReady, metav1.ConditionFalse, v1.ReasonDependencyProvisioning)
		if len(env.Status.Dependencies) != 1 {
			t.Errorf("deps = %+v, want the record kept while pending", env.Status.Dependencies)
		}
	})

	t.Run("deprovision error", func(t *testing.T) {
		f := newFake()
		f.set(func(f *fakeProvider) {
			f.deprovision = func(int, string) error { return errors.New("boom: secret detail") }
		})
		l, env := pruneFixture(t, f, "")
		res, err := l.r.pruneDependencies(t.Context(), env, env.DeepCopy(), nil)
		if err == nil || res == nil {
			t.Fatalf("res = %+v, err = %v, want a retryable error", res, err)
		}
		if c := condOf(env, CondDependenciesReady); c == nil || strings.Contains(c.Message, "secret detail") {
			t.Errorf("condition %+v must not carry the provider's raw error", c)
		}
	})

	t.Run("forgetting the record fails", func(t *testing.T) {
		l, env := pruneFixture(t, newFake(), "")
		l.patchErr = errors.New("apiserver down")
		before := errCount("DependencyRecord")
		res, err := l.r.pruneDependencies(t.Context(), env, env.DeepCopy(), nil)
		if err == nil || res == nil || !strings.Contains(err.Error(), "forget dependency") {
			t.Fatalf("res = %+v, err = %v, want the forget failure", res, err)
		}
		c := wantCond(t, env, CondDependenciesReady, metav1.ConditionFalse, v1.ReasonDependencyFailed)
		if !strings.Contains(c.Message, "recording dependencies failed") {
			t.Errorf("message = %q", c.Message)
		}
		if got := errCount("DependencyRecord") - before; got != 1 {
			t.Errorf("DependencyRecord moved by %v, want 1", got)
		}
	})

	t.Run("deleting the binding Secret fails", func(t *testing.T) {
		l, env := pruneFixture(t, newFake(), "sy-ns")
		// An apply client pointed at nothing: the Secret delete cannot succeed.
		l.r.Applier = &apply.Applier{Client: l.c, Reader: l.c, Config: &rest.Config{Host: "http://127.0.0.1:1"}, Scheme: l.r.Scheme}
		before := errCount("BindingDelete")
		res, err := l.r.pruneDependencies(t.Context(), env, env.DeepCopy(), nil)
		if err == nil || res == nil || !strings.Contains(err.Error(), "delete binding") {
			t.Fatalf("res = %+v, err = %v, want the binding delete failure", res, err)
		}
		c := wantCond(t, env, CondDependenciesReady, metav1.ConditionFalse, v1.ReasonDependencyFailed)
		if !strings.Contains(c.Message, "binding Secret failed") {
			t.Errorf("message = %q", c.Message)
		}
		if got := errCount("BindingDelete") - before; got != 1 {
			t.Errorf("BindingDelete moved by %v, want 1", got)
		}
	})
}

// A failed list in a watch handler loses a wake-up, not the work, but it must be counted.
func TestWatchListFailuresAreCounted(t *testing.T) {
	r := &EnvironmentReconciler{Client: listFails{}}
	for _, tc := range []struct {
		metric string
		call   func() []reconcile.Request
	}{
		{"DeploymentWatchList", func() []reconcile.Request {
			return r.envsForDeployment(context.Background(), &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: "ns"}})
		}},
		{"SystemWatchList", func() []reconcile.Request {
			return r.envsForSystem(context.Background(), &v1.System{ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: "team"}})
		}},
	} {
		before := errCount(tc.metric)
		if got := tc.call(); got != nil {
			t.Errorf("%s: requests = %v, want none", tc.metric, got)
		}
		if got := errCount(tc.metric) - before; got != 1 {
			t.Errorf("%s moved by %v, want 1", tc.metric, got)
		}
	}
}

func TestObserveRateLimitRecordsValueAndTime(t *testing.T) {
	ObserveRateLimit(1234)
	var rem, at dto.Metric
	if err := githubRateLimitRemaining.Write(&rem); err != nil || rem.Gauge.GetValue() != 1234 {
		t.Errorf("remaining = %v, %v", rem.Gauge.GetValue(), err)
	}
	if err := githubRateLimitObserved.Write(&at); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(time.Unix(int64(at.Gauge.GetValue()), 0)); d < 0 || d > time.Minute {
		t.Errorf("observed timestamp is %v ago, want now", d)
	}
}

func TestEnvsForSystemSelectsBySystemName(t *testing.T) {
	l := newLC(t,
		envObj("a", nil),
		envObj("b", func(e *v1.Environment) { e.Spec.SystemName = "other" }),
		envObj("c", nil),
	)
	got := l.r.envsForSystem(t.Context(), &v1.System{ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: "team"}})
	names := map[string]bool{}
	for _, r := range got {
		names[r.Name] = true
	}
	if len(got) != 2 || !names["a"] || !names["c"] {
		t.Errorf("requests = %v, want a and c", got)
	}
}
