package apply

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestPreviewLabel(t *testing.T) {
	if got := PreviewLabel(""); got != "e3b0c44298fc1c14" { // sha256("")
		t.Errorf("PreviewLabel(\"\") = %q", got)
	}
	a, b := PreviewLabel("sy-12345678-alice"), PreviewLabel("sy-12345678-bob")
	if a == b || !IsPreviewLabel(a) || !IsPreviewLabel(b) {
		t.Errorf("labels %q, %q: want distinct 16-hex labels", a, b)
	}
	for _, s := range []string{"", "e3b0c44298fc1c1", "e3b0c44298fc1c140", "E3B0C44298FC1C14", "e3b0c44298fc1c1g", "sy-12345678-alic"} {
		if IsPreviewLabel(s) {
			t.Errorf("IsPreviewLabel(%q) = true", s)
		}
	}
}

// The preview label is always stamped; allow-ingress-controller is always
// applied, admits only the controller's pods while preview is on, and nothing
// (zero rules, never an empty From) while it is off.
func TestPreviewIngressPolicy(t *testing.T) {
	needEnv(t)
	a, env := newApplier(), testEnv()
	ns, err := a.EnsureNamespace(t.Context(), env, nil)
	if err != nil {
		t.Fatal(err)
	}
	var nsObj corev1.Namespace
	if err := k8s.Get(t.Context(), types.NamespacedName{Name: ns}, &nsObj); err != nil {
		t.Fatal(err)
	}
	if got := nsObj.Labels[LabelPreview]; got != PreviewLabel(ns) {
		t.Errorf("namespace label %s = %q, want %q", LabelPreview, got, PreviewLabel(ns))
	}
	key := types.NamespacedName{Namespace: ns, Name: "allow-ingress-controller"}
	policy := func() networkingv1.NetworkPolicy {
		t.Helper()
		var np networkingv1.NetworkPolicy
		if err := k8s.Get(t.Context(), key, &np); err != nil {
			t.Fatal(err)
		}
		return np
	}
	if np := policy(); len(np.Spec.Ingress) != 0 || len(np.Spec.PolicyTypes) != 1 || np.Spec.PolicyTypes[0] != networkingv1.PolicyTypeIngress {
		t.Errorf("off: spec = %+v, want Ingress type and no rules", np.Spec)
	}

	pods := map[string]string{"app.kubernetes.io/name": "ingress-nginx"}
	a.Preview = &PreviewConfig{ControllerNamespace: "ingress-nginx", ControllerPodLabels: pods}
	if _, err := a.EnsureNamespace(t.Context(), env, nil); err != nil {
		t.Fatal(err)
	}
	on := func(what string) {
		t.Helper()
		np := policy()
		if len(np.Spec.Ingress) != 1 || len(np.Spec.Ingress[0].From) != 1 {
			t.Fatalf("%s: ingress = %+v, want one rule with one peer", what, np.Spec.Ingress)
		}
		p := np.Spec.Ingress[0].From[0]
		if p.NamespaceSelector == nil || p.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "ingress-nginx" ||
			p.PodSelector == nil || p.PodSelector.MatchLabels["app.kubernetes.io/name"] != "ingress-nginx" || len(p.PodSelector.MatchLabels) != 1 {
			t.Errorf("%s: peer = %+v, want the controller namespace AND its pod labels", what, p)
		}
	}
	on("on")

	np := policy()
	if err := k8s.Delete(t.Context(), &np); err != nil {
		t.Fatal(err)
	}
	if _, err := a.EnsureNamespace(t.Context(), env, nil); err != nil {
		t.Fatal(err)
	}
	on("recreated")

	a.Preview = nil
	if _, err := a.EnsureNamespace(t.Context(), env, nil); err != nil {
		t.Fatal(err)
	}
	if np := policy(); len(np.Spec.Ingress) != 0 {
		t.Errorf("turned off: ingress = %+v, want no rules", np.Spec.Ingress)
	}

	var quota corev1.ResourceQuota
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "stackyard-quota"}, &quota); err != nil {
		t.Fatal(err)
	}
	if _, ok := quota.Spec.Hard["count/ingresses.networking.k8s.io"]; !ok {
		t.Errorf("quota %v has no Ingress count", quota.Spec.Hard)
	}
}
