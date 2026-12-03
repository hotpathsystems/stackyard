package controller

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

// A key the System doesn't define is refused on every retry while it was not
// in the spec at a successful resolve (a typo).
func TestUnknownOverrideRefusedUntilItResolves(t *testing.T) {
	r, env := fixture(t, commitGood, func(_ *v1.System, e *v1.Environment) {
		e.Spec.Components["nope"] = v1.ComponentOverride{Commit: commitGood}
	})
	for range 2 {
		got, _, _ := reconcileOnce(t, r, env)
		wantCond(t, got, CondResolved, metav1.ConditionFalse, ReasonUnknownOverride)
	}
}

// A typo added to an Environment that already resolved is refused too.
func TestUnknownOverrideAddedLaterRefused(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	got, _, _ := reconcileOnce(t, r, env)
	wantCond(t, got, CondResolved, metav1.ConditionTrue, ReasonResolved)

	editEnv(t, env, func(e *v1.Environment) { e.Spec.Components["nope"] = v1.ComponentOverride{Commit: commitGood} })
	for range 2 {
		got, _, _ = reconcileOnce(t, r, env)
		wantCond(t, got, CondResolved, metav1.ConditionFalse, ReasonUnknownOverride)
	}
}

// A key the System drops after it resolved is ignored, and stays ignored
// across unrelated spec edits: removing a component or dependency from the
// System must not wedge every Environment that still names it.
func TestUnknownOverrideToleratedAfterSystemDropsIt(t *testing.T) {
	r, env := fixture(t, commitGood, func(s *v1.System, e *v1.Environment) {
		web := s.Spec.Components[0]
		web.Name = "api"
		s.Spec.Components = append(s.Spec.Components, web)
		e.Spec.Components["api"] = e.Spec.Components["web"]
	})
	got, _, _ := reconcileOnce(t, r, env)
	wantCond(t, got, CondResolved, metav1.ConditionTrue, ReasonResolved)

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

	editEnv(t, env, func(e *v1.Environment) { e.Spec.TTL = &metav1.Duration{Duration: 48 * time.Hour} })
	got, _, _ = reconcileOnce(t, r, env)
	wantCond(t, got, CondResolved, metav1.ConditionTrue, ReasonResolved)
}

// editEnv applies edit to the stored Environment (bumping its generation).
func editEnv(t *testing.T, env *v1.Environment, edit func(*v1.Environment)) {
	t.Helper()
	var cur v1.Environment
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &cur); err != nil {
		t.Fatal(err)
	}
	edit(&cur)
	if err := k8s.Update(t.Context(), &cur); err != nil {
		t.Fatal(err)
	}
}
