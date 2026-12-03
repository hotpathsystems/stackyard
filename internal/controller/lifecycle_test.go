package controller

import (
	"context"
	"errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// hookReader runs before/after hooks around each Get, to land an update at a precise point.
type hookReader struct {
	client.Reader
	before, after func()
	// fail, if set, can fail a Get before it is served.
	fail func(client.Object) error
}

func (h *hookReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if h.fail != nil {
		if err := h.fail(obj); err != nil {
			return err
		}
	}
	if h.before != nil {
		h.before()
	}
	err := h.Reader.Get(ctx, key, obj, opts...)
	if h.after != nil {
		h.after()
	}
	return err
}

type lc struct {
	t   *testing.T
	c   client.Client
	r   *EnvironmentReconciler
	now time.Time
	rec *record.FakeRecorder
	hr  *hookReader
	// afterStatusPatch runs once after the next status patch.
	afterStatusPatch func()
	// patchErr fails status patches; getErr fails Gets (through the cached client only).
	patchErr error
	getErr   func(client.Object) error
	// deleteHook replaces the next Delete when set; updateErr fails Updates.
	deleteHook func(c client.WithWatch, obj client.Object) error
	updateErr  func(client.Object) error
}

func newLC(t *testing.T, objs ...client.Object) *lc {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := v1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	l := &lc{t: t, now: t0, rec: record.NewFakeRecorder(50)}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(&v1.Environment{}).
		WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if l.getErr != nil {
				if err := l.getErr(obj); err != nil {
					return err
				}
			}
			return c.Get(ctx, key, obj, opts...)
		}, Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if l.deleteHook != nil {
				return l.deleteHook(c, obj)
			}
			return c.Delete(ctx, obj, opts...)
		}, Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if l.updateErr != nil {
				if err := l.updateErr(obj); err != nil {
					return err
				}
			}
			return c.Update(ctx, obj, opts...)
		}, Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			if l.updateErr != nil { // the finalizer is written with a metadata patch
				if err := l.updateErr(obj); err != nil {
					return err
				}
			}
			return c.Patch(ctx, obj, p, opts...)
		}, SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			if l.patchErr != nil {
				return l.patchErr
			}
			err := c.SubResource(sub).Patch(ctx, obj, p, opts...)
			if f := l.afterStatusPatch; f != nil && err == nil {
				l.afterStatusPatch = nil
				f()
			}
			return err
		}}).Build()
	l.c, l.hr = c, &hookReader{Reader: c}
	l.r = &EnvironmentReconciler{Client: c, APIReader: l.hr, Scheme: s, Recorder: l.rec, Now: func() time.Time { return l.now }}
	return l
}

func envObj(name string, mutate func(*v1.Environment)) *v1.Environment {
	e := &v1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team", UID: types.UID("uid-" + name), CreationTimestamp: metav1.NewTime(t0)},
		Spec:       v1.EnvironmentSpec{SystemName: "shop"},
	}
	if mutate != nil {
		mutate(e)
	}
	return e
}

func ttlEnv(d time.Duration) *v1.Environment {
	return envObj("alice", func(e *v1.Environment) { e.Spec.TTL = &metav1.Duration{Duration: d} })
}

func (l *lc) get(name string) *v1.Environment {
	l.t.Helper()
	var e v1.Environment
	if err := l.c.Get(l.t.Context(), types.NamespacedName{Namespace: "team", Name: name}, &e); err != nil {
		l.t.Fatal(err)
	}
	return &e
}

func (l *lc) reconcile(name string) reconcile.Result {
	l.t.Helper()
	res, err := l.r.Reconcile(l.t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "team", Name: name}})
	if err != nil && !isTerminal(err) {
		l.t.Fatalf("reconcile: %v", err)
	}
	return res
}

func (l *lc) update(name string, mutate func(*v1.Environment)) {
	l.t.Helper()
	e := l.get(name)
	mutate(e)
	if err := l.c.Update(l.t.Context(), e); err != nil {
		l.t.Fatal(err)
	}
}

func (l *lc) events() (reasons []string) {
	for {
		select {
		case ev := <-l.rec.Events:
			reasons = append(reasons, ev)
		default:
			return reasons
		}
	}
}

func countEvents(evs []string, reason string) (n int) {
	for _, e := range evs {
		if strings.Contains(e, " "+reason+" ") {
			n++
		}
	}
	return n
}

func TestExpiryBoundary(t *testing.T) {
	for _, tc := range []struct {
		name        string
		offset      time.Duration // from expiryTime
		wantDeleted bool
	}{
		{"1ns before", -time.Nanosecond, false},
		{"exactly at expiryTime", 0, true},
		{"after", time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLC(t, ttlEnv(time.Hour))
			l.reconcile("alice") // anchors
			exp := l.get("alice").Status.ExpiryTime.Time
			if want := t0.Add(time.Hour); !exp.Equal(want) {
				t.Fatalf("expiryTime = %s, want %s", exp, want)
			}
			l.now = exp.Add(tc.offset)
			l.reconcile("alice")
			got := l.get("alice")
			if deleted := !got.DeletionTimestamp.IsZero(); deleted != tc.wantDeleted {
				t.Fatalf("deleted = %t, want %t", deleted, tc.wantDeleted)
			}
			if tc.wantDeleted {
				wantCond(t, got, CondExpired, metav1.ConditionTrue, "Expired")
				if n := countEvents(l.events(), "Expired"); n != 1 {
					t.Errorf("Expired events = %d, want 1", n)
				}
			}
		})
	}
}

func TestExpiryWarnings(t *testing.T) {
	l := newLC(t, ttlEnv(72*time.Hour))
	step := func(at time.Duration, wantWarnings int) {
		t.Helper()
		l.now = t0.Add(at)
		l.reconcile("alice")
		l.reconcile("alice") // a second pass must not repeat it
		if n := countEvents(l.events(), "ExpiringSoon"); n != wantWarnings {
			t.Fatalf("at +%s: ExpiringSoon events = %d, want %d", at, n, wantWarnings)
		}
	}
	step(0, 0)
	step(48*time.Hour-time.Nanosecond, 0)
	step(48*time.Hour, 1) // exactly 24h left
	step(60*time.Hour, 0)
	step(71*time.Hour-time.Nanosecond, 0)
	step(71*time.Hour, 1) // exactly 1h left
	step(71*time.Hour+30*time.Minute, 0)
	if got := l.get("alice").DeletionTimestamp; !got.IsZero() {
		t.Fatal("deleted before expiry")
	}
}

func TestNextWake(t *testing.T) {
	for _, tc := range []struct{ left, want time.Duration }{
		{72 * time.Hour, 5 * time.Minute},               // capped at the resync
		{24*time.Hour + 2*time.Minute, 2 * time.Minute}, // next: the 24h warning
		{24 * time.Hour, 5 * time.Minute},               // next: the 1h warning, far away
		{time.Hour + time.Minute, time.Minute},          // next: the 1h warning
		{time.Hour, 5 * time.Minute},                    // next: expiry
		{90 * time.Second, 90 * time.Second},            // expiry before the resync
	} {
		if got := nextWake(tc.left); got != tc.want {
			t.Errorf("nextWake(%s) = %s, want %s", tc.left, got, tc.want)
		}
	}
}

func TestReconcileWakesAtBoundary(t *testing.T) {
	// A fake environment with no System requeues after 30s; the TTL wake must win when sooner.
	l := newLC(t, ttlEnv(24*time.Hour+10*time.Second))
	if res := l.reconcile("alice"); res.RequeueAfter != 10*time.Second {
		t.Fatalf("RequeueAfter = %s, want 10s (the 24h warning)", res.RequeueAfter)
	}
}

func TestReanchor(t *testing.T) {
	l := newLC(t, ttlEnv(72*time.Hour))
	l.reconcile("alice")
	l.now = t0.Add(48 * time.Hour)
	l.reconcile("alice")
	if n := countEvents(l.events(), "ExpiringSoon"); n != 1 {
		t.Fatalf("warnings = %d, want 1", n)
	}

	l.now = t0.Add(49 * time.Hour)
	l.update("alice", func(e *v1.Environment) { e.Spec.TTL = &metav1.Duration{Duration: 100 * time.Hour} })
	l.reconcile("alice")
	got := l.get("alice")
	if want := l.now.Add(100 * time.Hour); !got.Status.ExpiryTime.Time.Equal(want) {
		t.Fatalf("after ttl change expiryTime = %s, want %s", got.Status.ExpiryTime.Time, want)
	}

	l.now = t0.Add(60 * time.Hour)
	l.update("alice", func(e *v1.Environment) { e.Annotations = map[string]string{AnnotationExtend: "2026-12-05T00:00:00Z"} })
	l.reconcile("alice")
	if want := l.now.Add(100 * time.Hour); !l.get("alice").Status.ExpiryTime.Time.Equal(want) {
		t.Fatalf("after extend expiryTime = %s, want %s", l.get("alice").Status.ExpiryTime.Time, want)
	}

	// The same extend value again does not re-anchor; a new value does.
	l.now = t0.Add(61 * time.Hour)
	l.reconcile("alice")
	if want := t0.Add(60 * time.Hour).Add(100 * time.Hour); !l.get("alice").Status.ExpiryTime.Time.Equal(want) {
		t.Fatalf("unchanged extend moved expiryTime to %s", l.get("alice").Status.ExpiryTime.Time)
	}
	l.update("alice", func(e *v1.Environment) { e.Annotations[AnnotationExtend] = "again" })
	l.reconcile("alice")
	if want := l.now.Add(100 * time.Hour); !l.get("alice").Status.ExpiryTime.Time.Equal(want) {
		t.Fatalf("second extend expiryTime = %s, want %s", l.get("alice").Status.ExpiryTime.Time, want)
	}

	// A re-anchor re-arms the warnings: 1h left in the new life warns again.
	l.now = l.now.Add(100*time.Hour - time.Hour)
	l.reconcile("alice")
	if n := countEvents(l.events(), "ExpiringSoon"); n != 1 {
		t.Fatalf("warnings after re-anchor = %d, want 1", n)
	}
}

func TestExtendWinsRace(t *testing.T) {
	for _, tc := range []struct {
		name string
		// land the extend at this point of expire()
		hook func(l *lc) func()
		set  func(h *hookReader, f func())
	}{
		{"before the fresh read", func(l *lc) func() {
			return func() {
				l.update("alice", func(e *v1.Environment) { e.Annotations = map[string]string{AnnotationExtend: "x"} })
			}
		}, func(h *hookReader, f func()) { h.before = f }},
		{"after the fresh read (optimistic lock aborts the status patch)", func(l *lc) func() {
			return func() {
				l.update("alice", func(e *v1.Environment) { e.Annotations = map[string]string{AnnotationExtend: "x"} })
			}
		}, func(h *hookReader, f func()) { h.after = f }},
		{"after the status patch (resourceVersion precondition aborts the delete)", func(l *lc) func() {
			return func() {
				l.update("alice", func(e *v1.Environment) { e.Annotations = map[string]string{AnnotationExtend: "x"} })
			}
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLC(t, ttlEnv(time.Hour))
			l.reconcile("alice")
			l.now = t0.Add(time.Hour)
			once := false
			hook := tc.hook(l)
			if tc.set == nil {
				l.afterStatusPatch = hook
			} else {
				tc.set(l.hr, func() {
					if !once {
						once = true
						hook()
					}
				})
			}
			// The first Reconcile read (cached client) is the stale view; the hook fires inside expire().
			l.reconcile("alice")
			if !l.get("alice").DeletionTimestamp.IsZero() {
				t.Fatal("deleted although an extend landed first")
			}
			// The extend annotation re-anchors on the next reconcile and the environment lives.
			l.hr.before, l.hr.after = nil, nil
			l.reconcile("alice")
			got := l.get("alice")
			if want := l.now.Add(time.Hour); !got.Status.ExpiryTime.Time.Equal(want) || !got.DeletionTimestamp.IsZero() {
				t.Fatalf("expiryTime = %s deleted = %t, want %s alive", got.Status.ExpiryTime.Time, !got.DeletionTimestamp.IsZero(), want)
			}
		})
	}
}

func TestPinnedIsNotDeleted(t *testing.T) {
	l := newLC(t, ttlEnv(time.Hour))
	l.update("alice", func(e *v1.Environment) { e.Annotations = map[string]string{AnnotationPinned: "true"} })
	l.reconcile("alice")
	l.now = t0.Add(5 * time.Hour)
	l.reconcile("alice")
	l.reconcile("alice")
	got := l.get("alice")
	if !got.DeletionTimestamp.IsZero() {
		t.Fatal("pinned environment was deleted")
	}
	wantCond(t, got, CondExpired, metav1.ConditionTrue, "Pinned")
	if n := countEvents(l.events(), "Pinned"); n != 1 {
		t.Errorf("Pinned events = %d, want 1", n)
	}
	// Unpinning lets the next reconcile expire it.
	l.update("alice", func(e *v1.Environment) { delete(e.Annotations, AnnotationPinned) })
	l.reconcile("alice")
	if l.get("alice").DeletionTimestamp.IsZero() {
		t.Fatal("unpinned expired environment was not deleted")
	}
}

func TestNoTTLNeverExpires(t *testing.T) {
	l := newLC(t, envObj("alice", nil))
	l.reconcile("alice")
	l.now = t0.Add(100 * 365 * 24 * time.Hour)
	l.reconcile("alice")
	got := l.get("alice")
	if !got.DeletionTimestamp.IsZero() || got.Status.ExpiryTime != nil || got.Status.TTLAnchorTime != nil {
		t.Fatalf("no-ttl environment: deleted=%t expiryTime=%v anchor=%v", !got.DeletionTimestamp.IsZero(), got.Status.ExpiryTime, got.Status.TTLAnchorTime)
	}
	// Setting then removing a ttl clears expiryTime again.
	l.update("alice", func(e *v1.Environment) { e.Spec.TTL = &metav1.Duration{Duration: time.Hour} })
	l.reconcile("alice")
	if l.get("alice").Status.ExpiryTime == nil {
		t.Fatal("expiryTime not set")
	}
	l.update("alice", func(e *v1.Environment) { e.Spec.TTL = nil })
	l.reconcile("alice")
	if got := l.get("alice"); got.Status.ExpiryTime != nil || got.Status.TTLAnchorTime != nil {
		t.Fatalf("expiryTime not cleared: %+v", got.Status)
	}
}

func capEnv(name string, age time.Duration, mutate func(*v1.Environment)) *v1.Environment {
	return envObj(name, func(e *v1.Environment) {
		e.CreationTimestamp = metav1.NewTime(t0.Add(age))
		if mutate != nil {
			mutate(e)
		}
	})
}

func shopSystem(class string) *v1.System {
	return &v1.System{
		ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: "team"},
		Spec: v1.SystemSpec{Dependencies: []v1.SystemDependency{
			{Name: "postgres", Type: v1.DependencyTypePostgres, DefaultClass: class, AllowedClasses: []string{class}},
		}},
	}
}

func TestCapacity(t *testing.T) {
	two := int32(2)
	class := func(max *int32) map[string]v1.DependencyClass {
		return map[string]v1.DependencyClass{"pg": {Spec: v1.DependencyClassSpec{MaxEnvironments: max}}}
	}
	deployed := func(e *v1.Environment) { e.Status.AppliedRevision = "rev" }
	deleting := func(e *v1.Environment) {
		now := metav1.NewTime(t0)
		e.DeletionTimestamp = &now
		e.Finalizers = []string{Finalizer}
	}
	readyReason := func(reason string) func(*v1.Environment) {
		return func(e *v1.Environment) {
			e.Status.Conditions = []metav1.Condition{{Type: CondReady, Status: metav1.ConditionFalse, Reason: reason}}
		}
	}
	refused, wedged := readyReason("CapacityExceeded"), readyReason("SystemNotFound")
	started := func(e *v1.Environment) { e.Status.Namespace = "sy-x" }
	// Dependencies are recorded before the first provider call: provisioning
	// has started although there is no namespace or revision yet.
	provisioning := func(e *v1.Environment) {
		e.Status.Dependencies = []v1.ProvisionedDependency{{Name: "postgres", ClassName: "pg"}}
	}
	pinnedHolder := func(e *v1.Environment) {
		started(e)
		e.Status.Conditions = []metav1.Condition{{Type: CondExpired, Status: metav1.ConditionTrue, Reason: "Pinned"}}
	}
	for _, tc := range []struct {
		name     string
		objs     []client.Object // alongside the System
		global   int
		classes  map[string]v1.DependencyClass
		subject  string
		wantFull string // substring of the refusal; "" = admitted
	}{
		{"under the global cap", []client.Object{capEnv("a", 0, nil), capEnv("b", 1, nil)}, 3, nil, "b", ""},
		{"oldest admitted at a global cap of 1", []client.Object{capEnv("a", 0, nil), capEnv("b", 1, nil)}, 1, nil, "a", ""},
		{"newer refused at a global cap of 1", []client.Object{capEnv("a", 0, nil), capEnv("b", 1, nil)}, 1, nil, "b", "limit of 1 environments"},
		{"same age: UID breaks the tie", []client.Object{capEnv("a", 0, nil), capEnv("b", 0, nil)}, 1, nil, "b", "limit of 1"},
		{"deployed is never evicted by a lowered cap", []client.Object{capEnv("a", 0, nil), capEnv("b", 1, deployed)}, 1, nil, "b", ""},
		{"a deleting environment frees its slot", []client.Object{capEnv("a", 0, deleting), capEnv("b", 1, nil)}, 1, nil, "b", ""},
		{"class cap: first two admitted", []client.Object{capEnv("a", 0, nil), capEnv("b", 1, nil)}, 100, class(&two), "b", ""},
		{"class cap: third refused", []client.Object{capEnv("a", 0, nil), capEnv("b", 1, nil), capEnv("c", 2, nil)}, 100, class(&two), "c", `DependencyClass "pg" is at its limit of 2`},
		{"class cap: deployed exempt", []client.Object{capEnv("a", 0, nil), capEnv("b", 1, nil), capEnv("c", 2, deployed)}, 100, class(&two), "c", ""},
		{"class cap: deleting frees a slot", []client.Object{capEnv("a", 0, deleting), capEnv("b", 1, nil), capEnv("c", 2, nil)}, 100, class(&two), "c", ""},
		{"refused older one still queues ahead", []client.Object{capEnv("a", 0, refused), capEnv("b", 1, nil)}, 1, nil, "b", "limit of 1"},
		{"older one stopped for another reason holds no place", []client.Object{capEnv("a", 0, wedged), capEnv("b", 1, nil)}, 1, nil, "b", ""},
		{"a newer environment that holds capacity counts", []client.Object{capEnv("a", 0, nil), capEnv("b", 1, deployed)}, 1, nil, "a", "limit of 1"},
		{"a pinned environment keeps its slot", []client.Object{capEnv("a", 0, pinnedHolder), capEnv("b", 1, nil)}, 1, nil, "b", "limit of 1"},
		{"started provisioning is sticky", []client.Object{capEnv("a", 0, deployed), capEnv("b", 1, started)}, 1, nil, "b", ""},
		{"mid-provisioning counts against the global cap", []client.Object{capEnv("a", 0, nil), capEnv("b", 1, provisioning)}, 1, nil, "a", "limit of 1"},
		{"mid-provisioning is never refused", []client.Object{capEnv("a", 0, deployed), capEnv("b", 1, provisioning)}, 1, nil, "b", ""},
		{"mid-provisioning counts against the class cap", []client.Object{capEnv("a", 0, nil), capEnv("b", 1, provisioning), capEnv("c", 2, provisioning)}, 100, class(&two), "a", `DependencyClass "pg" is at its limit of 2`},
		{"mid-provisioning is exempt from the class cap", []client.Object{capEnv("a", 0, deployed), capEnv("b", 1, deployed), capEnv("c", 2, provisioning)}, 100, class(&two), "c", ""},
		{"class without a cap", []client.Object{capEnv("a", 0, nil), capEnv("b", 1, nil), capEnv("c", 2, nil)}, 100, class(nil), "c", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLC(t, append(tc.objs, shopSystem("pg"))...)
			l.r.MaxEnvironments = tc.global
			var sys v1.System
			if err := l.c.Get(t.Context(), types.NamespacedName{Namespace: "team", Name: "shop"}, &sys); err != nil {
				t.Fatal(err)
			}
			msg, err := l.r.capacity(t.Context(), l.get(tc.subject), &sys, tc.classes)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantFull == "" && msg != "" || tc.wantFull != "" && !strings.Contains(msg, tc.wantFull) {
				t.Fatalf("capacity = %q, want %q", msg, tc.wantFull)
			}
		})
	}
}

func TestCapacityExceededCondition(t *testing.T) {
	l := newLC(t, capEnv("a", 0, nil), capEnv("b", 1, nil), shopSystem("pg"))
	l.r.MaxEnvironments = 1
	res := l.reconcile("b")
	if res.RequeueAfter != time.Minute {
		t.Errorf("RequeueAfter = %s, want 1m", res.RequeueAfter)
	}
	c := wantCond(t, l.get("b"), CondReady, metav1.ConditionFalse, "CapacityExceeded")
	if !strings.Contains(c.Message, "limit of 1") {
		t.Errorf("message %q does not name the cap", c.Message)
	}
	if got := l.get("b").Status; got.Namespace != "" || got.DesiredRevision != "" {
		t.Errorf("provisioning started: %+v", got)
	}
	// Deleting the older one frees the slot: b is no longer refused.
	if err := l.c.Delete(t.Context(), l.get("a")); err != nil {
		t.Fatal(err)
	}
	if err := l.c.Get(t.Context(), client.ObjectKeyFromObject(l.get("b")), &v1.Environment{}); err != nil {
		t.Fatal(err)
	}
	l.reconcile("b")
	if c := condOf(l.get("b"), CondReady); c != nil && c.Reason == "CapacityExceeded" {
		t.Errorf("still refused after the slot freed: %+v", c)
	}
}

func TestMetrics(t *testing.T) {
	cond := func(typ string, s metav1.ConditionStatus, reason string) metav1.Condition {
		return metav1.Condition{Type: typ, Status: s, Reason: reason}
	}
	deleting := metav1.NewTime(t0.Add(-90 * time.Second))
	mk := func(name, ns string, mutate func(*v1.Environment)) *v1.Environment {
		return envObj(name, func(e *v1.Environment) { e.Namespace = ns; mutate(e) })
	}
	l := newLC(t,
		mk("ready", "team", func(e *v1.Environment) {
			e.Status.Conditions = []metav1.Condition{cond(CondReady, metav1.ConditionTrue, "Ready")}
		}),
		mk("notready", "team", func(e *v1.Environment) {
			e.Status.Conditions = []metav1.Condition{cond(CondReady, metav1.ConditionFalse, "WorkloadsNotAvailable")}
		}),
		mk("expired", "team", func(e *v1.Environment) {
			e.Status.Conditions = []metav1.Condition{cond(CondReady, metav1.ConditionTrue, "Ready"), cond(CondExpired, metav1.ConditionTrue, "Pinned")}
		}),
		mk("cap", "team", func(e *v1.Environment) {
			e.Status.Conditions = []metav1.Condition{cond(CondReady, metav1.ConditionFalse, "CapacityExceeded")}
		}),
		mk("fresh", "team", func(e *v1.Environment) {}),
		mk("term", "team", func(e *v1.Environment) { e.DeletionTimestamp = &deleting; e.Finalizers = []string{Finalizer} }),
		mk("term-nofin", "other", func(e *v1.Environment) { e.DeletionTimestamp = &deleting; e.Finalizers = []string{"other.dev/f"} }),
		mk("term-old", "team", func(e *v1.Environment) {
			d := metav1.NewTime(t0.Add(-10 * time.Minute))
			e.DeletionTimestamp = &d
			e.Finalizers = []string{Finalizer}
		}),
	)
	var cl client.Client = l.c
	c := &envCollector{now: func() time.Time { return t0 }}
	c.reader.Store(&cl)

	got := map[string]float64{}
	ch := make(chan prometheus.Metric, 32)
	c.Collect(ch)
	close(ch)
	for m := range ch {
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			t.Fatal(err)
		}
		got[d.Label[0].GetValue()+"/"+descName(m.Desc())] = d.Gauge.GetValue()
	}
	want := map[string]float64{
		"Ready/stackyard_environments": 1, "NotReady/stackyard_environments": 2, "Expired/stackyard_environments": 0, "Pinned/stackyard_environments": 1,
		"Terminating/stackyard_environments": 3, "CapacityExceeded/stackyard_environments": 1,
		"team/stackyard_finalizer_age_seconds": 600,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %v", got)
	}
}

func descName(d *prometheus.Desc) string {
	s := d.String() // Desc{fqName: "name", ...}
	const p = `fqName: "`
	_, rest, _ := strings.Cut(s, p)
	name, _, _ := strings.Cut(rest, `"`)
	return name
}

// The delete path against a real API server: the Expired condition and the
// resourceVersion-preconditioned delete, then teardown through the finalizer.
func TestExpiryDeletesEnvironment(t *testing.T) {
	r, env := fixture(t, commitGood, func(_ *v1.System, e *v1.Environment) { e.Spec.TTL = &metav1.Duration{Duration: time.Hour} })
	now := time.Now()
	r.Now = func() time.Time { return now }
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.ExpiryTime == nil || !got.DeletionTimestamp.IsZero() {
		t.Fatalf("first reconcile: expiryTime=%v deleting=%t", got.Status.ExpiryTime, !got.DeletionTimestamp.IsZero())
	}

	now = got.Status.ExpiryTime.Time // exactly at the boundary
	got, _, err = reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	if got.DeletionTimestamp.IsZero() {
		t.Fatal("expired environment was not deleted")
	}
	// (Deleting bumps metadata.generation, so only status and reason are checked.)
	if c := meta.FindStatusCondition(got.Status.Conditions, CondExpired); c == nil || c.Status != metav1.ConditionTrue || c.Reason != "Expired" {
		t.Fatalf("Expired condition = %+v", c)
	}

	// Teardown releases the finalizer.
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &v1.Environment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("environment still present after teardown: %v", err)
	}
}

func TestTerminalErrorDoesNotDisableExpiry(t *testing.T) {
	l := newLC(t, envObj("alice", func(e *v1.Environment) {
		e.Spec.TTL = &metav1.Duration{Duration: 2 * time.Hour}
		e.Spec.Trust = v1.TrustUntrusted // terminal: UntrustedNotSupported
	}))
	res, err := l.r.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "team", Name: "alice"}})
	if err != nil {
		t.Fatalf("terminal error must not be returned for an environment with a ttl: %v", err)
	}
	if res.RequeueAfter != nextWake(2*time.Hour) {
		t.Fatalf("RequeueAfter = %s, want the next boundary", res.RequeueAfter)
	}
	wantCond(t, l.get("alice"), CondReady, metav1.ConditionFalse, "UntrustedNotSupported")
	l.now = t0.Add(2 * time.Hour)
	l.reconcile("alice")
	if l.get("alice").DeletionTimestamp.IsZero() {
		t.Fatal("environment with a terminal error never expired")
	}
}

func TestWithWake(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		name      string
		res       ctrl.Result
		err       error
		left      time.Duration
		wantAfter time.Duration
		wantErr   bool
	}{
		{"no error: sooner wake wins", ctrl.Result{RequeueAfter: time.Hour}, nil, 90 * time.Second, 90 * time.Second, false},
		{"no error: own requeue is sooner", ctrl.Result{RequeueAfter: time.Second}, nil, 90 * time.Second, time.Second, false},
		{"terminal becomes a requeue", ctrl.Result{}, reconcile.TerminalError(boom), 3 * time.Hour, 5 * time.Minute, false},
		{"error near expiry retries in a minute", ctrl.Result{}, boom, 10 * time.Minute, time.Minute, false},
		{"error near expiry, expiry sooner than a minute", ctrl.Result{}, boom, 30 * time.Second, 30 * time.Second, false},
		{"error far from expiry keeps the backoff", ctrl.Result{}, boom, 3 * time.Hour, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := withWake(tc.res, tc.err, tc.left)
			if res.RequeueAfter != tc.wantAfter || (err != nil) != tc.wantErr {
				t.Fatalf("got (%s, %v), want (%s, err=%t)", res.RequeueAfter, err, tc.wantAfter, tc.wantErr)
			}
		})
	}
}

func TestWarningsSkipThresholdsAtOrAboveTTL(t *testing.T) {
	for _, tc := range []struct {
		ttl  time.Duration
		at   []time.Duration
		want []int // cumulative ExpiringSoon count after each step
	}{
		{2 * time.Hour, []time.Duration{0, time.Hour}, []int{0, 1}},           // 24h skipped, 1h kept
		{30 * time.Minute, []time.Duration{0, 29 * time.Minute}, []int{0, 0}}, // both skipped
		{time.Hour, []time.Duration{0}, []int{0}},                             // 1h == ttl: skipped
	} {
		l := newLC(t, ttlEnv(tc.ttl))
		total := 0
		for i, at := range tc.at {
			l.now = t0.Add(at)
			l.reconcile("alice")
			total += countEvents(l.events(), "ExpiringSoon")
			if total != tc.want[i] {
				t.Fatalf("ttl %s at +%s: warnings = %d, want %d", tc.ttl, at, total, tc.want[i])
			}
		}
	}
}

func TestEventsOnlyAfterStatusIsStored(t *testing.T) {
	l := newLC(t, ttlEnv(72*time.Hour))
	l.reconcile("alice")
	l.now = t0.Add(48 * time.Hour)
	l.patchErr = errors.New("apiserver down")
	if _, err := l.r.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "team", Name: "alice"}}); err == nil {
		t.Fatal("want the status patch error")
	}
	if n := countEvents(l.events(), "ExpiringSoon"); n != 0 {
		t.Fatalf("warning emitted although the status was not stored: %d", n)
	}
	l.patchErr = nil
	l.reconcile("alice")
	if n := countEvents(l.events(), "ExpiringSoon"); n != 1 {
		t.Fatalf("warnings after the patch succeeded = %d, want 1", n)
	}
}

func TestCapacityRefusalIsSteadyState(t *testing.T) {
	l := newLC(t, capEnv("a", 0, nil), capEnv("b", 1, nil), shopSystem("pg"))
	l.r.MaxEnvironments = 1
	before := errCount("CapacityExceeded")
	l.reconcile("b")
	got := l.get("b")
	wantCond(t, got, CondResolved, metav1.ConditionFalse, "CapacityExceeded")
	wantCond(t, got, CondReady, metav1.ConditionFalse, "CapacityExceeded")
	wantCond(t, got, CondDeployed, metav1.ConditionUnknown, "Blocked")
	if after := errCount("CapacityExceeded"); after != before {
		t.Errorf("reconcile_errors_total{CapacityExceeded} moved %v -> %v", before, after)
	}
}

func TestCapacityOtherSystemGetErrorIsNotSwallowed(t *testing.T) {
	two := int32(1)
	other := capEnv("a", 0, func(e *v1.Environment) { e.Namespace = "other" })
	l := newLC(t, other, capEnv("b", 1, nil), shopSystem("pg"))
	boom := errors.New("cache down")
	l.getErr = func(o client.Object) error {
		if _, ok := o.(*v1.System); ok {
			return boom
		}
		return nil
	}
	var sys v1.System
	sys.Name, sys.Namespace = "shop", "team"
	sys.Spec = shopSystem("pg").Spec
	_, err := l.r.capacity(t.Context(), l.get("b"), &sys, map[string]v1.DependencyClass{"pg": {Spec: v1.DependencyClassSpec{MaxEnvironments: &two}}})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the Get error", err)
	}
}

type listFails struct{ client.Client }

func (listFails) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("cache not synced")
}

func TestCollectorSurfacesListFailure(t *testing.T) {
	var cl client.Client = listFails{}
	c := &envCollector{now: time.Now}
	c.reader.Store(&cl)
	ch := make(chan prometheus.Metric, 8)
	c.Collect(ch)
	close(ch)
	n := 0
	for m := range ch {
		var d dto.Metric
		if err := m.Write(&d); err == nil {
			t.Errorf("got a valid metric %v after a failed list", d.String())
		}
		n++
	}
	if n == 0 {
		t.Fatal("no series and no error: the failure is invisible")
	}
	empty := &envCollector{now: time.Now}
	ch = make(chan prometheus.Metric, 8)
	empty.Collect(ch)
	if len(ch) == 0 {
		t.Fatal("nil reader produced neither series nor error")
	}
}

func TestCollectorConcurrentScrapes(t *testing.T) {
	l := newLC(t, capEnv("a", 0, nil), capEnv("b", 1, nil))
	var cl client.Client = l.c
	c := &envCollector{now: time.Now}
	c.reader.Store(&cl)
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(c)
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				if _, err := reg.Gather(); err != nil {
					t.Error(err)
					return
				}
				c.reader.Store(&cl) // SetupWithManager may swap the reader while scraping
			}
		}()
	}
	wg.Wait()
}

func errCount(reason string) float64 {
	var d dto.Metric
	_ = reconcileErrors.WithLabelValues(reason).Write(&d)
	return d.Counter.GetValue()
}

// A lost optimistic-lock race on the final status patch is routine under load:
// requeue quietly, no error, no metric.
func TestStatusPatchConflictRequeuesQuietly(t *testing.T) {
	l := newLC(t, ttlEnv(72*time.Hour))
	l.patchErr = apierrors.NewConflict(schema.GroupResource{Group: "stackyard.dev", Resource: "environments"}, "alice", errors.New("the object has been modified"))
	before := errCount("StatusPatch")
	res, err := l.r.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "team", Name: "alice"}})
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if res.RequeueAfter <= 0 {
		t.Error("no requeue set")
	}
	if got := errCount("StatusPatch") - before; got != 0 {
		t.Errorf("StatusPatch moved by %v, want 0", got)
	}
}
