package resolve

import (
	"errors"
	"testing"

	"k8s.io/utils/ptr"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/github"
)

func TestResolveRejectsBadInputs(t *testing.T) {
	tests := []struct {
		name string
		sys  func(*v1.System)
		env  map[string]v1.ComponentOverride
		refs *fakeRefs
	}{
		{"commit and ref", nil, map[string]v1.ComponentOverride{"web": {Commit: c1, Ref: "main", ImageDigest: d1}}, nil},
		{"ref and pull request", nil, map[string]v1.ComponentOverride{"web": {Ref: "main", PullRequest: ptr.To[int32](1)}}, nil},
		{"short commit from a client", nil, nil, &fakeRefs{commits: map[string]string{"acme/web@main": "abc123", "acme/api@trunk": c2}}},
		{"short commit pin does not panic", nil, map[string]v1.ComponentOverride{"web": {Commit: "abc", ImageDigest: d1}}, nil},
		{"dot repo", func(s *v1.System) { s.Spec.Components[0].Repo = "acme/.." }, map[string]v1.ComponentOverride{"web": {Commit: c1, ImageDigest: d1}}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sys := system()
			if tc.sys != nil {
				tc.sys(sys)
			}
			deps := Deps{Images: &fakeImages{digests: map[string]string{}}}
			if tc.refs != nil {
				deps.Refs = tc.refs
			}
			spec, err := Resolve(t.Context(), env(tc.env), sys, nil, deps)
			if !errors.Is(err, github.ErrInvalidRef) || spec.Hash != "" {
				t.Fatalf("got %+v, %v; want ErrInvalidRef and no spec", spec, err)
			}
		})
	}
}
