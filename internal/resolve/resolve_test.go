package resolve

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/github"
	"github.com/hotpathsystems/stackyard/internal/registry"
)

const (
	c1 = "1111111111111111111111111111111111111111"
	c2 = "2222222222222222222222222222222222222222"
	c3 = "3333333333333333333333333333333333333333"
	d1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	d2 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

func system() *v1.System {
	return &v1.System{Spec: v1.SystemSpec{Components: []v1.SystemComponent{
		{Name: "web", Repo: "acme/web", ChartPath: "chart", Image: "ghcr.io/acme/web", DefaultRef: "main"},
		{Name: "api", Repo: "acme/api", ChartPath: "deploy", Image: "ghcr.io/acme/api", DefaultRef: "trunk"},
	}}}
}

func env(o map[string]v1.ComponentOverride) *v1.Environment {
	return &v1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "alice"},
		Spec:       v1.EnvironmentSpec{Trust: v1.TrustTrusted, Components: o},
	}
}

// fakeRefs maps "repo@ref" to a commit, and records calls.
type fakeRefs struct {
	commits map[string]string
	prs     map[string]github.PRHead // "repo#n"
	err     error
	calls   []string
}

func (f *fakeRefs) CommitSHA(_ context.Context, repo, ref string) (string, error) {
	f.calls = append(f.calls, repo+"@"+ref)
	if f.err != nil {
		return "", f.err
	}
	if c, ok := f.commits[repo+"@"+ref]; ok {
		return c, nil
	}
	return "", github.ErrNotFound
}

func (f *fakeRefs) PullRequestHead(_ context.Context, repo string, n int32) (github.PRHead, error) {
	key := repo + "#" + strconv.Itoa(int(n))
	f.calls = append(f.calls, key)
	if h, ok := f.prs[key]; ok {
		return h, nil
	}
	return github.PRHead{}, github.ErrNotFound
}

// fakeImages maps "repo:tag" to a digest, and records lookups.
type fakeImages struct {
	digests map[string]string
	calls   []string
}

func (f *fakeImages) Digest(_ context.Context, ref string) (string, error) {
	f.calls = append(f.calls, ref)
	if d, ok := f.digests[ref]; ok {
		return d, nil
	}
	return "", registry.ErrImageNotFound
}

func TestResolve(t *testing.T) {
	refs := func() *fakeRefs {
		return &fakeRefs{
			commits: map[string]string{"acme/web@main": c1, "acme/api@trunk": c2, "acme/web@feature/x": c3},
			prs: map[string]github.PRHead{
				"acme/web#7": {SHA: c3, HeadRepo: "acme/web"},
				"acme/web#8": {SHA: c3, HeadRepo: "mallory/web"},
			},
		}
	}
	images := func() *fakeImages {
		return &fakeImages{digests: map[string]string{
			"ghcr.io/acme/web:sha-" + c1: d1, "ghcr.io/acme/api:sha-" + c2: d2, "ghcr.io/acme/web:sha-" + c3: d2,
		}}
	}
	tests := []struct {
		name       string
		env        *v1.Environment
		wantCommit map[string]string // component -> commit
		wantDigest map[string]string
		wantErr    error
	}{
		{"all defaults", env(nil), map[string]string{"web": c1, "api": c2}, map[string]string{"web": d1, "api": d2}, nil},
		{"commit wins, tag looked up", env(map[string]v1.ComponentOverride{"web": {Commit: c3}}),
			map[string]string{"web": c3, "api": c2}, map[string]string{"web": d2, "api": d2}, nil},
		{"ref", env(map[string]v1.ComponentOverride{"web": {Ref: "feature/x"}}),
			map[string]string{"web": c3, "api": c2}, map[string]string{"web": d2, "api": d2}, nil},
		{"pull request", env(map[string]v1.ComponentOverride{"web": {PullRequest: ptr.To[int32](7)}}),
			map[string]string{"web": c3, "api": c2}, map[string]string{"web": d2, "api": d2}, nil},
		{"imageDigest override with ref", env(map[string]v1.ComponentOverride{"web": {Ref: "feature/x", ImageDigest: d1}}),
			map[string]string{"web": c3, "api": c2}, map[string]string{"web": d1, "api": d2}, nil},
		{"fork pull request", env(map[string]v1.ComponentOverride{"web": {PullRequest: ptr.To[int32](8)}}), nil, nil, ErrFork},
		{"unknown pull request", env(map[string]v1.ComponentOverride{"web": {PullRequest: ptr.To[int32](6)}}), nil, nil, github.ErrNotFound},
		{"unknown ref", env(map[string]v1.ComponentOverride{"web": {Ref: "gone"}}), nil, nil, github.ErrNotFound},
		{"image not built yet", env(map[string]v1.ComponentOverride{"web": {Commit: c2}}), nil, nil, registry.ErrImageNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := Resolve(t.Context(), tc.env, system(), nil, Deps{Refs: refs(), Images: images()})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				if spec.Hash != "" || len(spec.Components) != 0 {
					t.Errorf("a failed resolution must return no spec, got %+v", spec)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range spec.Components {
				if c.ChartSource.Commit != tc.wantCommit[c.Name] || c.Image.Digest != tc.wantDigest[c.Name] {
					t.Errorf("%s = %s / %s, want %s / %s", c.Name, c.ChartSource.Commit, c.Image.Digest, tc.wantCommit[c.Name], tc.wantDigest[c.Name])
				}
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

// A fully pinned environment must not touch the network at all.
func TestResolvePinnedNeedsNoClients(t *testing.T) {
	spec, err := Resolve(t.Context(), env(map[string]v1.ComponentOverride{
		"web": {Commit: c1, ImageDigest: d1}, "api": {Commit: c2, ImageDigest: d2},
	}), system(), nil, Deps{})
	if err != nil || len(spec.Components) != 2 {
		t.Fatalf("got %+v, %v", spec, err)
	}
	if _, err := Resolve(t.Context(), env(nil), system(), nil, Deps{}); err == nil {
		t.Error("unpinned without clients must fail, not guess")
	}
}

func TestResolveTagTemplate(t *testing.T) {
	tpl, err := NewTagTemplate("build-{{.ShortCommit}}")
	if err != nil {
		t.Fatal(err)
	}
	images := &fakeImages{digests: map[string]string{"ghcr.io/acme/web:build-1111111": d1, "ghcr.io/acme/api:build-2222222": d2}}
	_, err = Resolve(t.Context(), env(map[string]v1.ComponentOverride{"web": {Commit: c1}, "api": {Commit: c2}}), system(), nil, Deps{Images: images, Tag: tpl})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(images.calls)
	if want := []string{"ghcr.io/acme/api:build-2222222", "ghcr.io/acme/web:build-1111111"}; !slices.Equal(images.calls, want) {
		t.Errorf("lookups = %v, want %v", images.calls, want)
	}
}

func TestNewTagTemplate(t *testing.T) {
	for _, bad := range []string{"{{.Nope}}", "{{", "", "a b", "-{{.Commit}}", "{{.Commit}}{{.Commit}}{{.Commit}}{{.Commit}}"} {
		if _, err := NewTagTemplate(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
	if _, err := NewTagTemplate(DefaultTagTemplate); err != nil {
		t.Error(err)
	}
}

func TestResolveDependencies(t *testing.T) {
	sys := func() *v1.System {
		s := system()
		s.Spec.Dependencies = []v1.SystemDependency{
			{Name: "postgres", Type: v1.DependencyTypePostgres, DefaultClass: "pg-small", AllowedClasses: []string{"pg-small", "pg-big", "ext"}},
		}
		return s
	}
	classes := map[string]v1.DependencyClass{
		"pg-small": {Spec: v1.DependencyClassSpec{Type: v1.DependencyTypePostgres}},
		"pg-big":   {Spec: v1.DependencyClassSpec{Type: v1.DependencyTypePostgres}},
		"ext":      {Spec: v1.DependencyClassSpec{Type: v1.DependencyTypeExternal}},
		"other":    {Spec: v1.DependencyClassSpec{Type: v1.DependencyTypePostgres}},
	}
	pinned := map[string]v1.ComponentOverride{"web": {Commit: c1, ImageDigest: d1}, "api": {Commit: c2, ImageDigest: d2}}
	with := func(class string) *v1.Environment {
		e := env(pinned)
		if class != "" {
			e.Spec.Dependencies = map[string]v1.DependencyBinding{"postgres": {ClassName: class}}
		}
		return e
	}
	tests := []struct {
		name      string
		env       *v1.Environment
		classes   map[string]v1.DependencyClass
		wantClass string
		wantRsn   string
	}{
		{"default class", with(""), classes, "pg-small", ""},
		{"override in allowed", with("pg-big"), classes, "pg-big", ""},
		{"override not allowed", with("other"), classes, "", v1.ReasonClassNotAllowed},
		{"class missing", with("pg-big"), map[string]v1.DependencyClass{"pg-small": classes["pg-small"]}, "", v1.ReasonClassNotFound},
		{"default class missing", with(""), nil, "", v1.ReasonClassNotFound},
		{"type mismatch", with("ext"), classes, "", v1.ReasonClassTypeMismatch},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := Resolve(t.Context(), tc.env, sys(), tc.classes, Deps{})
			var ce *ClassError
			if tc.wantRsn != "" {
				if !errors.As(err, &ce) || ce.Reason != tc.wantRsn || ce.Dependency != "postgres" {
					t.Fatalf("err = %v, want ClassError %s", err, tc.wantRsn)
				}
				if spec.Hash != "" {
					t.Error("failed resolution must return no spec")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := []v1.RevisionDependency{{Name: "postgres", ClassName: tc.wantClass, BindingSecretName: "postgres-binding"}}
			if !slices.Equal(spec.Dependencies, want) {
				t.Errorf("dependencies = %+v, want %+v", spec.Dependencies, want)
			}
		})
	}
}

// Golden: changing this value means every existing Revision is re-created.
func TestResolveGoldenHash(t *testing.T) {
	spec, err := Resolve(t.Context(), env(map[string]v1.ComponentOverride{
		"web": {Commit: c1, ImageDigest: d1},
		"api": {Commit: c2, ImageDigest: d2},
	}), system(), nil, Deps{})
	if err != nil {
		t.Fatal(err)
	}
	const want = "1f6993b23a434dfdda885d1ddfdf457eab567303e3777355f4cfbface629d01c"
	if spec.Hash != want {
		t.Fatalf("hash = %s, want %s", spec.Hash, want)
	}
}

// Golden for resolved inputs: the same refs and registry state hash the same,
// and equal to the pinned spelling of the same commits and digests.
func TestResolveResolvedInputsHashIdenticallyToPinned(t *testing.T) {
	refs := &fakeRefs{commits: map[string]string{"acme/web@main": c1, "acme/api@trunk": c2}}
	images := &fakeImages{digests: map[string]string{"ghcr.io/acme/web:sha-" + c1: d1, "ghcr.io/acme/api:sha-" + c2: d2}}
	got, err := Resolve(t.Context(), env(nil), system(), nil, Deps{Refs: refs, Images: images})
	if err != nil {
		t.Fatal(err)
	}
	const want = "1f6993b23a434dfdda885d1ddfdf457eab567303e3777355f4cfbface629d01c"
	if got.Hash != want {
		t.Fatalf("hash = %s, want %s", got.Hash, want)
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

// An override or binding the System doesn't define would otherwise be dropped
// silently: the Environment would run the default instead of the pin.
func TestResolveRejectsUnknownOverrides(t *testing.T) {
	ok := map[string]v1.ComponentOverride{"web": {Commit: c1, ImageDigest: d1}, "api": {Commit: c2, ImageDigest: d2}}
	typo := env(map[string]v1.ComponentOverride{"web": ok["web"], "api": ok["api"], "checkout-api": {Commit: c3}})
	dep := env(ok)
	dep.Spec.Dependencies = map[string]v1.DependencyBinding{"redis": {ClassName: "x"}}
	for name, e := range map[string]*v1.Environment{"component": typo, "dependency": dep} {
		t.Run(name, func(t *testing.T) {
			if err := UnknownOverrides(e, system(), nil); !errors.Is(err, ErrUnknownOverride) {
				t.Fatalf("err = %v, want ErrUnknownOverride", err)
			}
			// Keys known at the last resolve are the System's drops, not typos.
			if err := UnknownOverrides(e, system(), OverrideKeys(e)); err != nil {
				t.Errorf("with every key known: %v", err)
			}
			// Resolve itself ignores them: the controller decides whether a
			// key is a typo (refuse) or one the System has since dropped.
			if _, err := Resolve(t.Context(), e, system(), map[string]v1.DependencyClass{}, Deps{}); errors.Is(err, ErrUnknownOverride) {
				t.Errorf("Resolve refused an unknown key: %v", err)
			}
		})
	}
	if err := UnknownOverrides(env(ok), system(), nil); err != nil {
		t.Errorf("known keys: %v", err)
	}
}

type fakeArchives map[string]string // url -> digest

func (f fakeArchives) Digest(_ context.Context, u string) (string, error) {
	if d, ok := f[u]; ok {
		return d, nil
	}
	return "", github.ErrNoChart
}

func TestResolveExternalChartAndExtraImages(t *testing.T) {
	sys := system()
	sys.Spec.Components = sys.Spec.Components[:1]
	c := &sys.Spec.Components[0]
	c.Chart = &v1.ExternalChart{URL: "https://charts.example.com/common-1.tgz", ValuesFiles: []string{"values.yaml"}, TemplateFiles: []string{"raw_*.yaml"}}
	c.ExtraImages = []string{"ghcr.io/acme/web-migrations"}
	c.Values = &apiextensionsv1.JSON{Raw: []byte(`{"replicas":1}`)}
	images := &fakeImages{digests: map[string]string{"ghcr.io/acme/web-migrations:sha-" + c1: d2}}
	pinned := env(map[string]v1.ComponentOverride{"web": {Commit: c1, ImageDigest: d1}})
	spec, err := Resolve(t.Context(), pinned, sys, nil, Deps{Images: images, Archives: fakeArchives{c.Chart.URL: d2}})
	if err != nil {
		t.Fatal(err)
	}
	rc := spec.Components[0]
	if a := rc.ChartSource.Archive; a == nil || a.Digest != d2 || a.URL != c.Chart.URL || a.TemplateFiles[0] != "raw_*.yaml" {
		t.Errorf("archive = %+v, want the URL pinned to its digest with the layered files", a)
	}
	if len(rc.ExtraImages) != 1 || rc.ExtraImages[0] != (v1.RevisionImage{Repository: "ghcr.io/acme/web-migrations", Digest: d2}) {
		t.Errorf("extra images = %+v, want the migrations image resolved from the same commit", rc.ExtraImages)
	}
	if rc.Image.Digest != d1 || string(rc.Values.Raw) != `{"replicas":1}` {
		t.Errorf("image = %+v, values = %s", rc.Image, rc.Values.Raw)
	}
	if _, err := Resolve(t.Context(), pinned, sys, nil, Deps{Images: images}); err == nil {
		t.Error("an external chart without an archive client must fail")
	}
}

func TestHashInputs(t *testing.T) {
	sys := system()
	sys.Spec.Components = sys.Spec.Components[:1]
	c := &sys.Spec.Components[0]
	c.Chart = &v1.ExternalChart{URL: "https://charts.example.com/common-1.tgz"}
	c.Values = &apiextensionsv1.JSON{Raw: []byte(`{"replicas":1}`)}
	pinned := env(map[string]v1.ComponentOverride{"web": {Commit: c1, ImageDigest: d1}})
	hash := func(archive string, values string, extra ...string) string {
		t.Helper()
		sys := sys.DeepCopy()
		c := &sys.Spec.Components[0]
		c.Values = &apiextensionsv1.JSON{Raw: []byte(values)}
		c.ExtraImages = extra
		spec, err := Resolve(t.Context(), pinned, sys, nil, Deps{Images: &fakeImages{digests: map[string]string{"ghcr.io/acme/web-migrations:sha-" + c1: d2}}, Archives: fakeArchives{c.Chart.URL: archive}})
		if err != nil {
			t.Fatal(err)
		}
		h, err := Hash(spec)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	base := hash(d1, `{"replicas":1}`)
	if again := hash(d1, `{"replicas":1}`); again != base {
		t.Errorf("identical inputs hashed %s then %s", base, again)
	}
	for name, changed := range map[string]string{
		"archive digest": hash(d2, `{"replicas":1}`),
		"values":         hash(d1, `{"replicas":2}`),
		"extra image":    hash(d1, `{"replicas":1}`, "ghcr.io/acme/web-migrations"),
	} {
		if changed == base {
			t.Errorf("changing only the %s left the hash unchanged", name)
		}
	}
}
