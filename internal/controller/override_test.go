package controller

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/Jacobbrewer1/stackyard/api/v1alpha1"
)

// A key the System doesn't define is refused while the Environment's
// generation has never resolved (a typo), on every retry: observedGeneration
// is stamped even on failure, so it cannot be the signal.
func TestUnknownOverrideRefusedUntilItResolves(t *testing.T) {
	r, env := fixture(t, commitGood, func(_ *v1.System, e *v1.Environment) {
		e.Spec.Components["nope"] = v1.ComponentOverride{Commit: commitGood}
	})
	for range 2 {
		got, _, _ := reconcileOnce(t, r, env)
		wantCond(t, got, CondResolved, metav1.ConditionFalse, ReasonUnknownOverride)
	}
}

// Once a generation has resolved, a key the System later drops is ignored:
// removing a component or dependency from the System must not wedge every
// Environment that still names it (that is how a removed dependency is torn down).
func TestUnknownOverrideToleratedAfterSystemDropsIt(t *testing.T) {
	r, env := fixture(t, commitGood, func(s *v1.System, e *v1.Environment) {
		web := s.Spec.Components[0]
		web.Name = "api"
		s.Spec.Components = append(s.Spec.Components, web)
		e.Spec.Components["api"] = e.Spec.Components["web"]
	})
	got, _, _ := reconcileOnce(t, r, env)
	wantCond(t, got, CondResolved, metav1.ConditionTrue, ReasonResolved)
	if got.Status.ResolvedGeneration != got.Generation {
		t.Fatalf("resolvedGeneration = %d, want %d", got.Status.ResolvedGeneration, got.Generation)
	}

	var sys v1.System
	if err := k8s.Get(t.Context(), client.ObjectKey{Namespace: env.Namespace, Name: "shop"}, &sys); err != nil {
		t.Fatal(err)
	}
	sys.Spec.Components = sys.Spec.Components[:1] // drop "api"
	if err := k8s.Update(t.Context(), &sys); err != nil {
		t.Fatal(err)
	}
	got, _, _ = reconcileOnce(t, r, env)
	wantCond(t, got, CondResolved, metav1.ConditionTrue, ReasonResolved)
}
