package apply

import (
	"regexp"
	"strings"
	"testing"
)

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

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
