package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/apply"
)

// applyCount counts server-side applies per namespace. Every reconcile of an
// environment re-applies its guardrails, so it counts that environment's
// reconciles (the global controller metric would include other tests' leftovers).
type applyCount struct {
	client.Client
	mu sync.Mutex
	n  map[string]int
}

func (c *applyCount) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	if o, ok := obj.(interface{ GetNamespace() string }); ok {
		c.mu.Lock()
		if c.n == nil {
			c.n = map[string]int{}
		}
		c.n[o.GetNamespace()]++
		c.mu.Unlock()
	}
	return c.Client.Apply(ctx, obj, opts...)
}

func (c *applyCount) in(ns string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[ns]
}

// Guardrails are watched: deleting or editing one is repaired by the watch
// alone (the timers are an hour), and our own re-applies do not wake the
// reconciler again.
func TestManagerRepairsGuardrails(t *testing.T) {
	ctx, applies := startManager(t)
	ns := newNS(t)
	sys := &v1.System{
		ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: ns},
		Spec: v1.SystemSpec{Components: []v1.SystemComponent{{
			Name: "web", Repo: "acme/web", ChartPath: "deploy/chart", Image: "ghcr.io/acme/web", DefaultRef: "main",
		}}},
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
	waitFor(t, "WorkloadsNotAvailable", func() bool { return condIs(ctx, env, CondReady, "WorkloadsNotAvailable") })
	var cur v1.Environment
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(env), &cur); err != nil {
		t.Fatal(err)
	}
	wns := cur.Status.Namespace
	markAvailable(t, wns, "alice-web")
	waitFor(t, "Ready", func() bool { return condIs(ctx, env, CondReady, "Ready") })

	// Settled: our own no-op re-applies must not wake the reconciler.
	// stable polls until the apply count has not moved for 3s (bounded at 30s).
	stable := func() int {
		t.Helper()
		last, since := applies.in(wns), time.Now()
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if n := applies.in(wns); n != last {
				last, since = n, time.Now()
			} else if time.Since(since) >= 3*time.Second {
				return n
			}
		}
		t.Fatal("apply count never settled")
		return 0
	}
	settled := stable()

	// Quota status churns constantly in real clusters; it must not wake us.
	var q corev1.ResourceQuota
	qkey := types.NamespacedName{Namespace: wns, Name: "stackyard-quota"}
	if err := k8s.Get(ctx, qkey, &q); err != nil {
		t.Fatal(err)
	}
	q.Status.Hard, q.Status.Used = q.Spec.Hard, corev1.ResourceList{corev1.ResourcePods: resource.MustParse("3")}
	if err := k8s.Status().Update(ctx, &q); err != nil {
		t.Fatal(err)
	}
	if after := stable(); after != settled {
		t.Fatalf("%d guardrail applies after a quota status update, want 0", after-settled)
	}

	for _, tc := range []struct {
		obj  client.Object
		name string
	}{
		{&networkingv1.NetworkPolicy{}, "default-deny"},
		{&corev1.ResourceQuota{}, "stackyard-quota"},
		{&corev1.LimitRange{}, "stackyard-defaults"},
		{&corev1.ServiceAccount{}, apply.ApplyServiceAccount},
		{&rbacv1.RoleBinding{}, apply.ApplyServiceAccount},
	} {
		key := types.NamespacedName{Namespace: wns, Name: tc.name}
		if err := k8s.Get(ctx, key, tc.obj); err != nil {
			t.Fatalf("%T %s: %v", tc.obj, tc.name, err)
		}
		uid := tc.obj.GetUID()
		if err := k8s.Delete(ctx, tc.obj); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "restore of "+tc.name, func() bool {
			got := tc.obj.DeepCopyObject().(client.Object)
			return k8s.Get(ctx, key, got) == nil && got.GetUID() != uid
		})
	}

	// In-place edits are reverted: an extra RoleBinding subject (privilege) and a quota spec change.
	var rb rbacv1.RoleBinding
	rbKey := types.NamespacedName{Namespace: wns, Name: apply.ApplyServiceAccount}
	if err := k8s.Get(ctx, rbKey, &rb); err != nil {
		t.Fatal(err)
	}
	rb.Subjects = append(rb.Subjects, rbacv1.Subject{Kind: "User", APIGroup: rbacv1.GroupName, Name: "mallory"})
	if err := k8s.Update(ctx, &rb); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "RoleBinding subject removed", func() bool {
		var got rbacv1.RoleBinding
		return k8s.Get(ctx, rbKey, &got) == nil && len(got.Subjects) == 1
	})
	if err := k8s.Get(ctx, qkey, &q); err != nil {
		t.Fatal(err)
	}
	want := q.Spec.Hard[corev1.ResourcePods]
	q.Spec.Hard[corev1.ResourcePods] = resource.MustParse("9999")
	if err := k8s.Update(ctx, &q); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "quota spec reverted", func() bool {
		var got corev1.ResourceQuota
		return k8s.Get(ctx, qkey, &got) == nil && got.Spec.Hard.Pods().Cmp(want) == 0
	})

	// Editing default-deny (dropping egress) is reverted.
	var np networkingv1.NetworkPolicy
	key := types.NamespacedName{Namespace: wns, Name: "default-deny"}
	if err := k8s.Get(ctx, key, &np); err != nil {
		t.Fatal(err)
	}
	np.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
	if err := k8s.Update(ctx, &np); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "default-deny edit reverted", func() bool {
		var got networkingv1.NetworkPolicy
		return k8s.Get(ctx, key, &got) == nil && len(got.Spec.PolicyTypes) == 2
	})
}
