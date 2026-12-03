package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/apply"
	"github.com/hotpathsystems/stackyard/internal/github"
	"github.com/hotpathsystems/stackyard/internal/registry"
)

// fakeRefs answers every ref with one movable commit.
type fakeRefs struct {
	mu     sync.Mutex
	commit string
	err    error
	pr     github.PRHead
}

func (f *fakeRefs) set(commit string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commit, f.err = commit, err
}

func (f *fakeRefs) CommitSHA(context.Context, string, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.commit, f.err
}

func (f *fakeRefs) PullRequestHead(context.Context, string, int32) (github.PRHead, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pr, f.err
}

// fakeImages answers every lookup with digest, or err.
type fakeImages struct {
	mu  sync.Mutex
	err error
}

func (f *fakeImages) set(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeImages) Digest(_ context.Context, ref string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return "", fmt.Errorf("%w: %s", f.err, ref)
	}
	return digest, nil
}

// ensureClass creates the cluster-scoped DependencyClass name if it is missing.
func ensureClass(t *testing.T, name string, typ v1.DependencyType) {
	t.Helper()
	c := &v1.DependencyClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.DependencyClassSpec{Type: typ}}
	switch typ {
	case v1.DependencyTypePostgres:
		c.Spec.Postgres = &v1.PostgresClassSpec{ClusterName: "pg", ClusterNamespace: "databases"}
	case v1.DependencyTypeExternal:
		c.Spec.External = &v1.ExternalClassSpec{SecretName: "s", SecretNamespace: "n"}
	}
	if err := k8s.Create(t.Context(), c); client.IgnoreAlreadyExists(err) != nil {
		t.Fatal(err)
	}
}

func useRef(e *v1.Environment) {
	e.Spec.Components["web"] = v1.ComponentOverride{Ref: "main", ImageDigest: digest}
}

func TestMovingRefCreatesNewRevision(t *testing.T) {
	refs := &fakeRefs{commit: commitGood}
	r, env := fixture(t, commitGood, func(_ *v1.System, e *v1.Environment) { useRef(e) })
	r.Refs = refs

	revisionCommit := func(name string) string {
		var rev v1.EnvironmentRevision
		if err := k8s.Get(t.Context(), client.ObjectKey{Namespace: env.Namespace, Name: name}, &rev); err != nil {
			t.Fatal(err)
		}
		return rev.Spec.Components[0].ChartSource.Commit
	}

	a, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	wantCond(t, a, CondResolved, metav1.ConditionTrue, "Resolved")
	if a.Status.DesiredRevision == "" || a.Status.AppliedRevision != a.Status.DesiredRevision {
		t.Fatalf("desired=%q applied=%q", a.Status.DesiredRevision, a.Status.AppliedRevision)
	}
	if got := revisionCommit(a.Status.DesiredRevision); got != commitGood {
		t.Errorf("revision commit = %s, want the resolved SHA, never the ref", got)
	}

	// Same ref, same commit: nothing new.
	same, _, err := reconcileOnce(t, r, env)
	if err != nil || same.Status.DesiredRevision != a.Status.DesiredRevision {
		t.Fatalf("unchanged ref changed the revision: %q -> %q (%v)", a.Status.DesiredRevision, same.Status.DesiredRevision, err)
	}

	// The ref moves: a new Revision is desired and applied.
	refs.set(commitSlim, nil)
	b, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	if b.Status.DesiredRevision == a.Status.DesiredRevision || b.Status.AppliedRevision != b.Status.DesiredRevision {
		t.Fatalf("after move: desired=%q applied=%q, old %q", b.Status.DesiredRevision, b.Status.AppliedRevision, a.Status.DesiredRevision)
	}
	if got := revisionCommit(b.Status.DesiredRevision); got != commitSlim {
		t.Errorf("new revision commit = %s, want %s", got, commitSlim)
	}
	var revs v1.EnvironmentRevisionList
	if err := k8s.List(t.Context(), &revs, client.InNamespace(env.Namespace)); err != nil || len(revs.Items) != 2 {
		t.Fatalf("revisions = %d, %v; want 2", len(revs.Items), err)
	}

	// It moves to a commit whose chart does not exist: desired follows at
	// once, applied stays on the last revision that really deployed.
	const missing = "4444444444444444444444444444444444444444"
	refs.set(missing, nil)
	c, res, err := reconcileOnce(t, r, env)
	if err != nil || res.RequeueAfter != refRetry { // a moving ref is polled: the chart may be pushed later
		t.Fatalf("err = %v, requeue = %v, want a retry in %v for ChartNotFound", err, res.RequeueAfter, refRetry)
	}
	if revisionCommit(c.Status.DesiredRevision) != missing || c.Status.AppliedRevision != b.Status.AppliedRevision {
		t.Errorf("desired=%q applied=%q, want desired at the new commit and applied still %q", c.Status.DesiredRevision, c.Status.AppliedRevision, b.Status.AppliedRevision)
	}
	wantCond(t, c, CondDeployed, metav1.ConditionFalse, "ChartNotFound")
}

func TestResolveReasons(t *testing.T) {
	now := time.Now()
	const (
		terminal = "terminal"
		retry    = "retry"
		requeue  = "requeue"
	)
	tests := []struct {
		name    string
		mutate  func(*v1.System, *v1.Environment)
		refs    func(*fakeRefs)
		images  error
		reason  string
		kind    string
		requeue [2]time.Duration // inclusive bounds when kind == requeue
	}{
		{"ref not found", useRef2, func(f *fakeRefs) { f.set("", github.ErrNotFound) }, nil, "RefNotFound", requeue, [2]time.Duration{refRetry, refRetry}},
		{"rate limited", useRef2, func(f *fakeRefs) {
			f.set("", &github.RateLimitedError{Reset: now.Add(2 * time.Minute)})
		}, nil, "RateLimited", requeue, [2]time.Duration{2 * time.Minute, 2*time.Minute + 10*time.Second}},
		{"github transport error", useRef2, func(f *fakeRefs) { f.set("", errors.New(`Get "http://internal.example/x": body {"secret":1}`)) }, nil, "ResolveFailed", retry, [2]time.Duration{}}, //nolint:revive // net/http's own error text
		{"invalid ref", useRef2, func(f *fakeRefs) { f.set("", fmt.Errorf("%w: ref", github.ErrInvalidRef)) }, nil, "InvalidRef", terminal, [2]time.Duration{}},
		{"registry not allowed", func(_ *v1.System, e *v1.Environment) { e.Spec.Components["web"] = v1.ComponentOverride{Ref: "main"} },
			func(f *fakeRefs) { f.set(commitGood, nil) }, registry.ErrRegistryNotAllowed, "RegistryNotAllowed", terminal, [2]time.Duration{}},
		{"fork pull request", func(_ *v1.System, e *v1.Environment) {
			e.Spec.Components["web"] = v1.ComponentOverride{PullRequest: ptr.To[int32](3), ImageDigest: digest}
		}, func(f *fakeRefs) {
			f.pr = github.PRHead{SHA: commitGood, HeadRepo: "mallory/web"}
			f.set(commitGood, nil)
		},
			nil, "UntrustedNotSupported", terminal, [2]time.Duration{}},
		{"image not built", func(_ *v1.System, e *v1.Environment) { e.Spec.Components["web"] = v1.ComponentOverride{Ref: "main"} },
			func(f *fakeRefs) { f.set(commitGood, nil) }, registry.ErrImageNotFound, "ImageNotFound", requeue, [2]time.Duration{imageRetry, imageRetry}},
		{"class not allowed", withDep(t, "pg-stub", "pg-other"), nil, nil, "ClassNotAllowed", requeue, [2]time.Duration{resolveRetry, resolveRetry}},
		{"class not found", withDep(t, "pg-absent", ""), nil, nil, "ClassNotFound", requeue, [2]time.Duration{resolveRetry, resolveRetry}},
		{"class type mismatch", withDep(t, "ext-stub", ""), nil, nil, "ClassTypeMismatch", requeue, [2]time.Duration{resolveRetry, resolveRetry}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, env := fixture(t, commitGood, tc.mutate)
			refs, images := &fakeRefs{}, &fakeImages{err: tc.images}
			if tc.refs != nil {
				tc.refs(refs)
			}
			r.Refs, r.Images, r.Now = refs, images, func() time.Time { return now }
			got, res, err := reconcileOnce(t, r, env)
			switch tc.kind {
			case terminal:
				if !isTerminal(err) {
					t.Fatalf("err = %v, want terminal", err)
				}
			case retry:
				if err == nil || isTerminal(err) {
					t.Fatalf("err = %v, want a retryable error", err)
				}
			case requeue:
				if err != nil || res.RequeueAfter < tc.requeue[0] || res.RequeueAfter > tc.requeue[1] {
					t.Fatalf("err = %v, RequeueAfter = %v, want %v", err, res.RequeueAfter, tc.requeue)
				}
			}
			c := wantCond(t, got, CondResolved, metav1.ConditionFalse, tc.reason)
			if strings.Contains(c.Message, "internal.example") || strings.Contains(c.Message, "secret") {
				t.Errorf("condition message %q leaks the transport error", c.Message)
			}
			wantCond(t, got, CondReady, metav1.ConditionFalse, tc.reason)
			wantCond(t, got, CondDeployed, metav1.ConditionUnknown, "Blocked")
			if got.Status.DesiredRevision != "" || got.Status.Namespace != "" {
				t.Errorf("a failed resolution must create nothing: desired=%q namespace=%q", got.Status.DesiredRevision, got.Status.Namespace)
			}
		})
	}
}

func useRef2(_ *v1.System, e *v1.Environment) { useRef(e) }

// withDep gives the System a postgres dependency whose default class is def
// (allowing only pg-stub and ext-stub) and binds override when set. Classes
// pg-stub and ext-stub exist; pg-absent does not.
func withDep(t *testing.T, def, override string) func(*v1.System, *v1.Environment) {
	t.Helper()
	return func(s *v1.System, e *v1.Environment) {
		ensureClass(t, "pg-stub", v1.DependencyTypePostgres)
		ensureClass(t, "ext-stub", v1.DependencyTypeExternal)
		s.Spec.Dependencies = []v1.SystemDependency{{
			Name: "postgres", Type: v1.DependencyTypePostgres, DefaultClass: def, AllowedClasses: slices.Compact([]string{def, "ext-stub"}),
		}}
		if override != "" {
			e.Spec.Dependencies = map[string]v1.DependencyBinding{"postgres": {ClassName: override}}
		}
	}
}

func TestImageNotFoundTimesOut(t *testing.T) {
	base := time.Now()
	now := base
	refs, images := &fakeRefs{commit: commitGood}, &fakeImages{err: registry.ErrImageNotFound}
	r, env := fixture(t, commitGood, func(_ *v1.System, e *v1.Environment) {
		e.Spec.Components["web"] = v1.ComponentOverride{Ref: "main"}
	})
	r.Refs, r.Images, r.Now = refs, images, func() time.Time { return now }
	r.ResolutionTimeout = 15 * time.Minute

	step := func(at time.Duration, wantReason string, wantRequeue time.Duration) *v1.Environment {
		t.Helper()
		now = base.Add(at)
		got, res, err := reconcileOnce(t, r, env)
		if err != nil || res.RequeueAfter != wantRequeue {
			t.Fatalf("at +%v: err = %v, RequeueAfter = %v, want %v", at, err, res.RequeueAfter, wantRequeue)
		}
		wantCond(t, got, CondResolved, metav1.ConditionFalse, wantReason)
		return got
	}
	step(0, "ImageNotFound", imageRetry)
	step(14*time.Minute, "ImageNotFound", imageRetry)
	step(16*time.Minute, "ResolutionTimedOut", refRetry)
	// Still waiting: the timeout clock is not restarted by the reason change.
	step(20*time.Minute, "ResolutionTimedOut", refRetry)

	// The ref moves to a commit whose image is also missing: a new wait, not a timeout.
	refs.set(commitSlim, nil)
	step(21*time.Minute, "ImageNotFound", imageRetry)
	refs.set(commitGood, nil)
	step(22*time.Minute, "ImageNotFound", imageRetry)

	// CI catches up: resolution recovers by itself.
	images.set(nil)
	now = base.Add(23 * time.Minute)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	wantCond(t, got, CondResolved, metav1.ConditionTrue, "Resolved")
}

// A DependencyClass that appears later wakes the Environments that waited for it.
func TestManagerWakesOnDependencyClass(t *testing.T) {
	needEnv(t)
	mgr, err := ctrl.NewManager(testRest, ctrl.Options{
		Scheme:     scheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	r := &EnvironmentReconciler{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Scheme: scheme,
		Charts:  reconciler().Charts,
		Applier: &apply.Applier{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Config: testRest, Scheme: scheme},
		// Long timers: only the DependencyClass watch can wake the environment.
		RequeueAfter: time.Hour, ReadyRequeueAfter: time.Hour,
	}
	if err := r.SetupWithManager(t.Context(), mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	}()

	ns := newNS(t)
	class := "pg-late-" + ns
	sys := &v1.System{
		ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: ns},
		Spec: v1.SystemSpec{
			Components: []v1.SystemComponent{{Name: "web", Repo: "acme/web", ChartPath: "deploy/chart", Image: "ghcr.io/acme/web", DefaultRef: "main"}},
			Dependencies: []v1.SystemDependency{{
				Name: "postgres", Type: v1.DependencyTypePostgres, DefaultClass: class, AllowedClasses: []string{class},
			}},
		},
	}
	env := &v1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: ns},
		Spec: v1.EnvironmentSpec{SystemName: "shop", Components: map[string]v1.ComponentOverride{
			"web": {Commit: commitGood, ImageDigest: digest},
		}},
	}
	for _, o := range []client.Object{sys, env} {
		if err := k8s.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "ClassNotFound", func() bool { return condIs(ctx, env, CondResolved, "ClassNotFound") })
	ensureClass(t, class, v1.DependencyTypePostgres)
	// Resolution now passes; dependency provisioning is the next thing that can stop it.
	waitFor(t, "resolved", func() bool { return condIs(ctx, env, CondResolved, "Resolved") })
}

// A previously Ready environment keeps running its applied revision when
// resolution fails transiently: only Resolved goes False.
func TestTransientResolveFailureKeepsReady(t *testing.T) {
	refs := &fakeRefs{commit: commitGood}
	r, env := fixture(t, commitGood, func(_ *v1.System, e *v1.Environment) { useRef(e) })
	r.Refs = refs
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	markAvailable(t, got.Status.Namespace, "alice-web")
	got, _, err = reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	wantCond(t, got, CondReady, metav1.ConditionTrue, "Ready")
	applied := got.Status.AppliedRevision

	refs.set("", &github.RateLimitedError{Reset: time.Now().Add(time.Minute)})
	got, res, err := reconcileOnce(t, r, env)
	if err != nil || res.RequeueAfter <= 0 {
		t.Fatalf("err = %v, RequeueAfter = %v", err, res.RequeueAfter)
	}
	wantCond(t, got, CondResolved, metav1.ConditionFalse, "RateLimited")
	wantCond(t, got, CondDeployed, metav1.ConditionTrue, "Applied")
	wantCond(t, got, CondReady, metav1.ConditionTrue, "Ready")
	if got.Status.AppliedRevision != applied {
		t.Errorf("applied revision changed to %q", got.Status.AppliedRevision)
	}

	// A terminal failure (an edit that cannot resolve) does block.
	refs.set("", fmt.Errorf("%w: ref", github.ErrInvalidRef))
	got, _, err = reconcileOnce(t, r, env)
	if !isTerminal(err) {
		t.Fatalf("err = %v, want terminal", err)
	}
	wantCond(t, got, CondReady, metav1.ConditionFalse, "InvalidRef")
}

// A failing DependencyClass read is reported, not silent.
func TestClassGetErrorSetsCondition(t *testing.T) {
	r, env := fixture(t, commitGood, func(s *v1.System, _ *v1.Environment) {
		s.Spec.Dependencies = []v1.SystemDependency{{Name: "postgres", Type: v1.DependencyTypePostgres, DefaultClass: "pg-x", AllowedClasses: []string{"pg-x"}}}
	})
	r.Client = failGet{r.Client}
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
	if err == nil || isTerminal(err) {
		t.Fatalf("err = %v, want a retryable error", err)
	}
	var got v1.Environment
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &got); err != nil {
		t.Fatal(err)
	}
	wantCond(t, &got, CondResolved, metav1.ConditionFalse, "ResolveFailed")
}

// failGet fails reads of DependencyClasses.
type failGet struct{ client.Client }

func (f failGet) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*v1.DependencyClass); ok {
		return errors.New("boom")
	}
	return f.Client.Get(ctx, key, obj, opts...)
}

// A chart fault on a commit that came from a moving source (ref, pull request,
// System default ref) is retried, so a fix pushed to the branch is picked up;
// the same fault on a pinned commit stays terminal.
func TestChartFaultOnMovingSourceRetries(t *testing.T) {
	const missing = "4444444444444444444444444444444444444444"
	sources := map[string]func(*v1.Environment){
		"ref": useRef,
		"pullRequest": func(e *v1.Environment) {
			e.Spec.Components["web"] = v1.ComponentOverride{PullRequest: ptr.To[int32](7), ImageDigest: digest}
		},
		"defaultRef": func(e *v1.Environment) { e.Spec.Components["web"] = v1.ComponentOverride{ImageDigest: digest} },
		"commit":     func(*v1.Environment) {},
	}
	faults := map[string]struct{ commit, reason string }{
		"render rejected": {commitRole, "RenderRejected"},
		"chart rejected":  {commitSymlink, "ChartRejected"},
		"chart not found": {missing, "ChartNotFound"},
	}
	for src, set := range sources {
		for fault, f := range faults {
			t.Run(src+"/"+fault, func(t *testing.T) {
				r, env := fixture(t, f.commit, func(_ *v1.System, e *v1.Environment) { set(e) })
				r.Refs = &fakeRefs{commit: f.commit, pr: github.PRHead{SHA: f.commit, HeadRepo: "acme/web"}}
				r.Images = &fakeImages{}
				got, res, err := reconcileOnce(t, r, env)
				wantCond(t, got, CondDeployed, metav1.ConditionFalse, f.reason)
				if src == "commit" {
					if !isTerminal(err) {
						t.Fatalf("pinned: err = %v, want terminal", err)
					}
					return
				}
				if err != nil || res.RequeueAfter != refRetry {
					t.Fatalf("moving %s: err = %v, requeue = %v, want nil and %v", src, err, res.RequeueAfter, refRetry)
				}
			})
		}
	}
}
