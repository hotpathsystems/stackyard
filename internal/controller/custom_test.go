package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/Jacobbrewer1/stackyard/api/v1alpha1"
)

const (
	widgetKind = "widgets.example.com/v1/Widget"
	gadgetKind = "widgets.example.com/v1/Gadget"
	gizmoKind  = "widgets.example.com/v1/Gizmo" // no CRD installed
	sizeRule   = "object.spec.size <= 3"
)

func customOf(kind, rule string) v1.CustomKind {
	return v1.CustomKind{
		Kind:  kind,
		Rules: []v1.CustomKindRule{{Expression: rule, Message: "size must be at most 3"}},
		Ready: "has(object.status) && object.status.phase == 'Ready'",
	}
}

func customPolicy(name, ceiling string, kinds ...v1.CustomKind) v1.ChartPolicy {
	p := policyOf(name, []string{"team"}, nil, ceiling)
	p.Spec.CustomKinds = kinds
	return p
}

func TestDecideCustom(t *testing.T) {
	a := customPolicy("a", "stackyard-ceiling-a", customOf(widgetKind, sizeRule))
	b := customPolicy("b", "stackyard-ceiling-a", customOf("widgets.example.com/v1/Bolt", sizeRule), customOf("aa.example.com/v1/Aardvark", sizeRule))
	elsewhere := customPolicy("c", "stackyard-ceiling-c", customOf(widgetKind, sizeRule))
	elsewhere.Spec.Selector.Namespaces = []string{"other"}

	d, err := decide("team", "shop", []v1.ChartPolicy{a, b, elsewhere})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"aa.example.com/v1/Aardvark", "widgets.example.com/v1/Bolt", widgetKind}
	if fmt.Sprint(d.customKeys()) != fmt.Sprint(want) {
		t.Errorf("custom keys = %v, want %v (sorted union of the matching policies)", d.customKeys(), want)
	}
	if d.Ceiling != "stackyard-ceiling-a" {
		t.Errorf("ceiling = %q: a custom-only policy's ceiling must count", d.Ceiling)
	}
	if d.fingerprint() == "" {
		t.Error("fingerprint is empty for a decision with custom kinds")
	}
	if tight, _ := decide("team", "shop", []v1.ChartPolicy{customPolicy("a", "stackyard-ceiling-a", customOf(widgetKind, "object.spec.size <= 1"))}); tight.fingerprint() == "" || tight.fingerprint() == d.fingerprint() {
		t.Error("a changed rule must change the fingerprint")
	}
	if none, _ := decide("team", "shop", nil); none.fingerprint() != "" {
		t.Error("no custom kinds must fingerprint to \"\" so existing environments do not churn")
	}

	t.Run("same kind in two policies conflicts", func(t *testing.T) {
		_, err := decide("team", "shop", []v1.ChartPolicy{a, customPolicy("z", "stackyard-ceiling-a", customOf(widgetKind, "true"))})
		if !errors.Is(err, errPolicyConflict) || !strings.Contains(err.Error(), "a and z") {
			t.Fatalf("err = %v, want a conflict naming both policies", err)
		}
	})
	t.Run("same group and Kind at another version conflicts", func(t *testing.T) {
		_, err := decide("team", "shop", []v1.ChartPolicy{a, customPolicy("z", "stackyard-ceiling-a", customOf("widgets.example.com/v2/Widget", "true"))})
		if !errors.Is(err, errPolicyConflict) {
			t.Fatalf("err = %v, want a conflict", err)
		}
	})
	t.Run("bad CEL", func(t *testing.T) {
		_, err := decide("team", "shop", []v1.ChartPolicy{customPolicy("bad", "stackyard-ceiling-a", customOf(widgetKind, "object.spec.size <<"))})
		if !errors.Is(err, errPolicyRuleInvalid) || !strings.Contains(err.Error(), "bad") || !strings.Contains(err.Error(), widgetKind) {
			t.Fatalf("err = %v, want errPolicyRuleInvalid naming the policy and kind", err)
		}
	})
	t.Run("bad ready", func(t *testing.T) {
		k := customOf(widgetKind, sizeRule)
		k.Ready = "object.status.phase"
		if _, err := decide("team", "shop", []v1.ChartPolicy{customPolicy("bad", "stackyard-ceiling-a", k)}); !errors.Is(err, errPolicyRuleInvalid) {
			t.Fatalf("err = %v, want errPolicyRuleInvalid", err)
		}
	})
}

// ---- envtest ----

func widgetTpl(size int) string {
	return fmt.Sprintf("apiVersion: widgets.example.com/v1\nkind: Widget\nmetadata: {name: w}\nspec: {size: %d}\n", size)
}

// customSetup creates a ceiling for the test resources and a ChartPolicy allowing kinds for shop in ns.
func customSetup(t *testing.T, ns string, kinds ...v1.CustomKind) string {
	t.Helper()
	ceiling := "stackyard-ceiling-w-" + ns
	ceilingRole(t, ceiling, map[string]string{v1.LabelCeiling: "true"}, rbacv1.PolicyRule{
		APIGroups: []string{"widgets.example.com"}, Resources: []string{"widgets", "gadgets"},
		Verbs: []string{"get", "list", "create", "patch", "delete"},
	})
	p := customPolicy("w-"+ns, ceiling, kinds...)
	p.Spec.Selector = v1.ChartPolicySelector{Namespaces: []string{ns}, Systems: []string{"shop"}}
	if err := k8s.Create(t.Context(), &p); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), &p) })
	return p.Name
}

func setCustomKinds(t *testing.T, policy string, kinds ...v1.CustomKind) {
	t.Helper()
	var p v1.ChartPolicy
	if err := k8s.Get(t.Context(), types.NamespacedName{Name: policy}, &p); err != nil {
		t.Fatal(err)
	}
	p.Spec.CustomKinds = kinds
	if err := k8s.Update(t.Context(), &p); err != nil {
		t.Fatal(err)
	}
}

func widget(ns string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("widgets.example.com/v1")
	u.SetKind("Widget")
	u.SetNamespace(ns)
	u.SetName("w")
	return u
}

func TestCustomKindLifecycle(t *testing.T) {
	rbacSetup(t)
	r, env := fixture(t, chartCommit(widgetTpl(2)), nil)
	rec := record.NewFakeRecorder(50)
	r.Recorder = rec
	policy := customSetup(t, env.Namespace, customOf(widgetKind, sizeRule))

	// Applied, but Ready waits for the kind's ready expression.
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	wantCond(t, got, CondDeployed, metav1.ConditionTrue, "Applied")
	ready := wantCond(t, got, CondReady, metav1.ConditionFalse, ReasonWorkloadsNotAvailable)
	if ready.Message != "waiting for: Widget/w (not ready)" {
		t.Errorf("Ready message = %q", ready.Message)
	}
	if got.Status.AppliedPolicy == "" {
		t.Error("status.appliedPolicy is empty after applying a custom kind")
	}
	ns := got.Status.Namespace
	w := widget(ns)
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(w), w); err != nil {
		t.Fatal(err)
	}

	// The Widget reports ready.
	if err := unstructured.SetNestedField(w.Object, "Ready", "status", "phase"); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Update(t.Context(), w); err != nil {
		t.Fatal(err)
	}
	got, _, _ = reconcileOnce(t, r, env)
	wantCond(t, got, CondReady, metav1.ConditionTrue, ReasonReady)

	// A tightened rule reaches the environment already deployed.
	prev := got.Status.AppliedPolicy
	setCustomKinds(t, policy, customOf(widgetKind, "object.spec.size <= 1"))
	got = reconcileUntil(t, r, env, "the tightened rule to reject the chart", deployedWith("RenderRejected"))
	if c := condOf(got, CondDeployed); !strings.Contains(c.Message, "size must be at most 3") {
		t.Errorf("message = %q, want the rule message", c.Message)
	}
	if got.Status.AppliedPolicy != prev {
		t.Errorf("appliedPolicy moved to %q without a successful apply", got.Status.AppliedPolicy)
	}

	// Dropping the kind deletes the Widget the chart applied.
	setCustomKinds(t, policy, customOf(gizmoKind, sizeRule))
	got = reconcileUntil(t, r, env, "the Widget to be revoked", func(*v1.Environment) bool {
		return !exists(t, client.ObjectKeyFromObject(w), widget(ns))
	})
	if len(got.Status.Inventory) != 0 {
		t.Errorf("inventory = %+v, want the revoked Widget removed", got.Status.Inventory)
	}
	var sawRevoked bool
	for len(rec.Events) > 0 {
		sawRevoked = sawRevoked || strings.Contains(<-rec.Events, ReasonPolicyRevoked)
	}
	if !sawRevoked {
		t.Error("want a PolicyRevoked Warning Event")
	}
}

func TestCustomKindRuleRejectsChart(t *testing.T) {
	rbacSetup(t)
	r, env := fixture(t, chartCommit(widgetTpl(9)), nil)
	customSetup(t, env.Namespace, customOf(widgetKind, sizeRule))
	got, _, err := reconcileOnce(t, r, env)
	if !isTerminal(err) {
		t.Fatalf("err = %v, want terminal", err)
	}
	c := wantCond(t, got, CondDeployed, metav1.ConditionFalse, v1.ReasonRenderRejected)
	if !strings.Contains(c.Message, "size must be at most 3") {
		t.Errorf("message = %q, want the rule message", c.Message)
	}
	if len(got.Status.Inventory) != 0 {
		t.Errorf("a rejected chart applied %v", got.Status.Inventory)
	}
}

func TestCustomKindInvalidRuleFailsClosed(t *testing.T) {
	rbacSetup(t)
	r, env := fixture(t, chartCommit(widgetTpl(2)), nil)
	policy := customSetup(t, env.Namespace, customOf(widgetKind, sizeRule))
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	ns := got.Status.Namespace
	binding := types.NamespacedName{Namespace: ns, Name: "stackyard-ceiling"}
	if !exists(t, binding, &rbacv1.RoleBinding{}) {
		t.Fatal("the ceiling binding was not granted")
	}

	setCustomKinds(t, policy, customOf(widgetKind, "object.spec.size <<"))
	got = reconcileUntil(t, r, env, "PolicyRuleInvalid", func(e *v1.Environment) bool {
		c := condOf(e, CondResolved)
		return c != nil && c.Reason == ReasonPolicyRuleInvalid
	})
	if c := condOf(got, CondResolved); c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, policy) || !strings.Contains(c.Message, widgetKind) {
		t.Errorf("Resolved = %+v, want False naming the policy and kind", c)
	}
	if exists(t, binding, &rbacv1.RoleBinding{}) {
		t.Error("grants must be revoked while the policy is invalid")
	}
}

// A kind the cluster cannot use as a namespaced custom kind is refused with the reason, not applied.
func TestCustomKindUnusable(t *testing.T) {
	rbacSetup(t)
	for _, tc := range []struct{ kind, tpl, want string }{
		{gadgetKind, "apiVersion: widgets.example.com/v1\nkind: Gadget\nmetadata: {name: g}\n", "is cluster-scoped; only namespaced custom kinds can be allowed"},
		{gizmoKind, "apiVersion: widgets.example.com/v1\nkind: Gizmo\nmetadata: {name: g}\n", "is not served by this cluster (is its CRD installed?)"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			r, env := fixture(t, chartCommit(tc.tpl), nil)
			customSetup(t, env.Namespace, customOf(tc.kind, "true"))
			got, _, err := reconcileOnce(t, r, env)
			if !isTerminal(err) {
				t.Fatalf("err = %v, want terminal", err)
			}
			c := wantCond(t, got, CondDeployed, metav1.ConditionFalse, v1.ReasonRenderRejected)
			if !strings.Contains(c.Message, tc.want) {
				t.Errorf("message = %q, want it to contain %q", c.Message, tc.want)
			}
		})
	}
}
