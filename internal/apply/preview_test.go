package apply

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestPreviewLabel(t *testing.T) {
	if got := PreviewLabel(""); got != "e3b0c44298fc1c14" { // sha256("")
		t.Errorf("PreviewLabel(\"\") = %q", got)
	}
	if a, b := PreviewLabel("sy-12345678-alice"), PreviewLabel("sy-12345678-bob"); a == b {
		t.Errorf("labels %q, %q: want distinct", a, b)
	}
	var off *Preview
	on := &Preview{Domain: "preview.test", Class: "nginx"}
	if off.Host("ns") != "" || off.Fingerprint() != "" || on.Host("") != "" {
		t.Error("previews off (or no namespace) must give no host and no fingerprint")
	}
	if on.Host("ns") != PreviewLabel("ns")+".preview.test" || on.Fingerprint() == "" {
		t.Errorf("on: host %q fingerprint %q", on.Host("ns"), on.Fingerprint())
	}
	// Subdomains and Prefixes off leave the fingerprint as it was before the setting existed:
	// upgrading does not re-render every environment.
	if sum := sha256.Sum256([]byte("preview.test\x00nginx\x00")); on.Fingerprint() != hex.EncodeToString(sum[:8]) {
		t.Errorf("fingerprint %q changed with subdomains and prefixes off", on.Fingerprint())
	}
	for _, changed := range []*Preview{{Domain: "other.test", Class: "nginx"}, {Domain: "preview.test", Class: "traefik"}, {Domain: "preview.test", Class: "nginx", Annotations: []string{"a.b/c"}}, {Domain: "preview.test", Class: "nginx", Subdomains: true}, {Domain: "preview.test", Class: "nginx", Prefixes: true}, {Domain: "preview.test", Class: "nginx", Pinned: map[string][]string{"a.b/c": {"x,y"}}}, {Domain: "preview.test", Class: "nginx", Pinned: map[string][]string{"a.b/c": {"x", "y"}}}} {
		if changed.Fingerprint() == on.Fingerprint() {
			t.Errorf("%+v: fingerprint unchanged", changed)
		}
	}
}

// Pin order does not change the fingerprint; duplicates do not either.
func TestFingerprintPinnedOrder(t *testing.T) {
	a := &Preview{Domain: "preview.test", Class: "nginx", Pinned: map[string][]string{"a.b/c": {"x", "y"}, "d.e/f": {"z"}}}
	b := &Preview{Domain: "preview.test", Class: "nginx", Pinned: map[string][]string{"d.e/f": {"z"}, "a.b/c": {"y", "x", "x"}}}
	if a.Fingerprint() != b.Fingerprint() {
		t.Error("pin order or duplicates changed the fingerprint")
	}
	if b.Pinned["a.b/c"][0] != "y" {
		t.Error("Fingerprint reordered the caller's slice")
	}
	if empty := (&Preview{Domain: "preview.test", Class: "nginx", Pinned: map[string][]string{}}); empty.Fingerprint() != (&Preview{Domain: "preview.test", Class: "nginx"}).Fingerprint() {
		t.Error("an empty pin map changed the fingerprint")
	}
}

// Subdomains, Prefixes and both give four different fingerprints with the baseline.
func TestPreviewFingerprintModesDistinct(t *testing.T) {
	seen := map[string]string{}
	for name, p := range map[string]*Preview{
		"baseline":   {Domain: "preview.test", Class: "nginx"},
		"subdomains": {Domain: "preview.test", Class: "nginx", Subdomains: true},
		"prefixes":   {Domain: "preview.test", Class: "nginx", Prefixes: true},
		"both":       {Domain: "preview.test", Class: "nginx", Subdomains: true, Prefixes: true},
	} {
		if other, dup := seen[p.Fingerprint()]; dup {
			t.Errorf("%s and %s share fingerprint %q", name, other, p.Fingerprint())
		}
		seen[p.Fingerprint()] = name
	}
}

// The preview label is always stamped; allow-ingress-controller is always
// applied, admits only the controller's pods while preview is on, and nothing
// (zero rules, never an empty From) while it is off.
func TestPreviewIngressPolicy(t *testing.T) {
	needEnv(t)
	a, env := newApplier(), testEnv()
	ns, err := a.EnsureNamespace(t.Context(), env, nil, "")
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
	a.Preview = &Preview{Domain: "preview.test", Class: "nginx", ControllerNamespace: "ingress-nginx", ControllerPodLabels: pods}
	if _, err := a.EnsureNamespace(t.Context(), env, nil, ""); err != nil {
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
	if _, err := a.EnsureNamespace(t.Context(), env, nil, ""); err != nil {
		t.Fatal(err)
	}
	on("recreated")

	a.Preview = nil
	if _, err := a.EnsureNamespace(t.Context(), env, nil, ""); err != nil {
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
