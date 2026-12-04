package apply

import (
	"regexp"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// podSecurity picks the enforce level; warn and audit stay restricted, and a
// later call converges enforce.
func TestEnsureNamespacePodSecurity(t *testing.T) {
	needEnv(t)
	a, env := newApplier(), testEnv()
	for _, level := range []v1.PodSecurityLevel{"baseline", "restricted"} {
		ns, err := a.EnsureNamespace(t.Context(), env, nil, level)
		if err != nil {
			t.Fatal(err)
		}
		var nsObj corev1.Namespace
		if err := k8s.Get(t.Context(), types.NamespacedName{Name: ns}, &nsObj); err != nil {
			t.Fatal(err)
		}
		for k, want := range map[string]string{"enforce": string(level), "warn": "restricted", "audit": "restricted"} {
			if got := nsObj.Labels["pod-security.kubernetes.io/"+k]; got != want {
				t.Errorf("after %s: label %s = %q, want %q", level, k, got, want)
			}
		}
	}
}

func TestNamespaceName(t *testing.T) {
	tests := []struct{ name, env string }{
		{"short", "alice"},
		{"max length env name", strings.Repeat("a", 253)},
		{"truncation lands on a dash", strings.Repeat("a", 50) + "-bbbbbb"},
		{"dots", "alice.checkout.v2"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := NamespaceName("uid-1", tc.env)
			if len(got) > 63 || !dnsLabel.MatchString(got) || !strings.HasPrefix(got, "sy-") {
				t.Errorf("NamespaceName = %q (len %d)", got, len(got))
			}
			if got != NamespaceName("uid-1", tc.env) {
				t.Error("not deterministic")
			}
			if got == NamespaceName("uid-2", tc.env) {
				t.Error("different UIDs must differ")
			}
		})
	}
	if got := NamespaceName("uid-1", "alice"); !strings.HasSuffix(got, "-alice") || len(got) != len("sy-12345678-alice") {
		t.Errorf("got %q", got)
	}
}
