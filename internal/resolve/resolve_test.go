package resolve

import (
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/Jacobbrewer1/stackyard/api/v1alpha1"
)

const (
	c1 = "1111111111111111111111111111111111111111"
	c2 = "2222222222222222222222222222222222222222"
	d1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	d2 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

func system() *v1.System {
	return &v1.System{Spec: v1.SystemSpec{Components: []v1.SystemComponent{
		{Name: "web", Repo: "acme/web", ChartPath: "chart", Image: "ghcr.io/acme/web", DefaultRef: "main"},
		{Name: "api", Repo: "acme/api", ChartPath: "deploy", Image: "ghcr.io/acme/api", DefaultRef: "main"},
	}}}
}

func env(o map[string]v1.ComponentOverride) *v1.Environment {
	return &v1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "alice"},
		Spec:       v1.EnvironmentSpec{Trust: v1.TrustTrusted, Components: o},
	}
}

func TestLiteral(t *testing.T) {
	both := map[string]v1.ComponentOverride{
		"web": {Commit: c1, ImageDigest: d1},
		"api": {Commit: c2, ImageDigest: d2},
	}
	tests := []struct {
		name    string
		env     *v1.Environment
		wantErr error
	}{
		{"pinned", env(both), nil},
		{"no overrides", env(nil), ErrResolutionNotImplemented},
		{"missing digest", env(map[string]v1.ComponentOverride{"web": {Commit: c1, ImageDigest: d1}, "api": {Commit: c2}}), ErrResolutionNotImplemented},
		{"ref only", env(map[string]v1.ComponentOverride{"web": {Ref: "main"}, "api": {Commit: c2, ImageDigest: d2}}), ErrResolutionNotImplemented},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := Literal(tc.env, system())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if len(spec.Components) != 2 || spec.Components[0].Name != "api" {
				t.Errorf("components not sorted by name: %+v", spec.Components)
			}
			if got, _ := Hash(spec); got != spec.Hash {
				t.Errorf("hash %s does not match recomputed %s", spec.Hash, got)
			}
		})
	}
}

// Golden: changing this value means every existing Revision is re-created.
func TestLiteralGoldenHash(t *testing.T) {
	spec, err := Literal(env(map[string]v1.ComponentOverride{
		"web": {Commit: c1, ImageDigest: d1},
		"api": {Commit: c2, ImageDigest: d2},
	}), system())
	if err != nil {
		t.Fatal(err)
	}
	const want = "032826052bbfedaa6db7da022e01a8f1631fa2dd263f4824538542c76b9e13d4"
	if spec.Hash != want {
		t.Fatalf("hash = %s, want %s", spec.Hash, want)
	}
}

func TestRevisionName(t *testing.T) {
	h := strings.Repeat("ab", 32)
	if got := RevisionName("alice", h); got != "alice-abababababab"[:len("alice-")+10] {
		t.Errorf("got %s", got)
	}
	if got := RevisionName(strings.Repeat("x", 253), h); len(got) > 253 {
		t.Errorf("len %d", len(got))
	}
}
