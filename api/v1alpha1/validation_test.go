package v1alpha1_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

var k8s client.Client

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		// Tests call needEnv and skip visibly.
		return m.Run()
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start envtest:", err)
		return 1
	}
	defer func() { _ = env.Stop() }()
	scheme := runtime.NewScheme()
	if err := errors.Join(corev1.AddToScheme(scheme), v1.AddToScheme(scheme)); err != nil {
		fmt.Fprintln(os.Stderr, "scheme:", err)
		return 1
	}
	k8s, err = client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintln(os.Stderr, "client:", err)
		return 1
	}
	return m.Run()
}

// needEnv skips the test visibly when no envtest assets are available.
func needEnv(t *testing.T) {
	t.Helper()
	if k8s == nil {
		t.Skip("KUBEBUILDER_ASSETS is unset: run via `task test`")
	}
}

// newNS creates a namespace unique to the test.
func newNS(t *testing.T) string {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "t-"}}
	if err := k8s.Create(context.Background(), ns); err != nil {
		t.Fatal(err)
	}
	return ns.Name
}

// check creates obj and asserts it is accepted (wantErr == "") or rejected
// as invalid with a message containing wantErr.
func check(t *testing.T, obj client.Object, wantErr string) {
	t.Helper()
	err := k8s.Create(context.Background(), obj)
	if wantErr == "" {
		if err != nil {
			t.Fatalf("want accepted, got %v", err)
		}
		return
	}
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("want invalid containing %q, got %v", wantErr, err)
	}
}

const (
	sha40 = "3f2c3f2c3f2c3f2c3f2c3f2c3f2c3f2c3f2c3f2c"
	dig   = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func TestDependencyClass(t *testing.T) {
	needEnv(t)
	pg := &v1.PostgresClassSpec{ClusterName: "c", ClusterNamespace: "n"}
	ext := &v1.ExternalClassSpec{SecretName: "s", SecretNamespace: "n"}
	tests := []struct {
		name    string
		spec    v1.DependencyClassSpec
		wantErr string
	}{
		{"postgres ok", v1.DependencyClassSpec{Type: v1.DependencyTypePostgres, Postgres: pg}, ""},
		{"external ok", v1.DependencyClassSpec{Type: v1.DependencyTypeExternal, External: ext}, ""},
		{"neither set", v1.DependencyClassSpec{Type: v1.DependencyTypePostgres}, "exactly one"},
		{"both set", v1.DependencyClassSpec{Type: v1.DependencyTypePostgres, Postgres: pg, External: ext}, "exactly one"},
		{"type mismatch", v1.DependencyClassSpec{Type: v1.DependencyTypeExternal, Postgres: pg}, "exactly one"},
		{"zero statementTimeout", v1.DependencyClassSpec{Type: v1.DependencyTypePostgres, Postgres: &v1.PostgresClassSpec{ClusterName: "c", ClusterNamespace: "n", StatementTimeout: &metav1.Duration{}}}, "at least 1ms"},
		{"positive timeouts ok", v1.DependencyClassSpec{Type: v1.DependencyTypePostgres, Postgres: &v1.PostgresClassSpec{ClusterName: "c", ClusterNamespace: "n", StatementTimeout: &metav1.Duration{Duration: time.Second}, LockTimeout: &metav1.Duration{Duration: time.Second}, IdleInTransactionSessionTimeout: &metav1.Duration{Duration: time.Second}}}, ""},
		{"bad type", v1.DependencyClassSpec{Type: "mysql", Postgres: pg}, "Unsupported value"},
		{"external egress ok", v1.DependencyClassSpec{Type: v1.DependencyTypeExternal, External: &v1.ExternalClassSpec{SecretName: "s", SecretNamespace: "n",
			Egress: []v1.ExternalEgress{{CIDR: "10.0.0.0/8", Ports: []int32{5432}}, {CIDR: "2001:db8::/32", Ports: []int32{5432, 6432}}}}}, ""},
		{"external egress bad cidr", v1.DependencyClassSpec{Type: v1.DependencyTypeExternal, External: &v1.ExternalClassSpec{SecretName: "s", SecretNamespace: "n",
			Egress: []v1.ExternalEgress{{CIDR: "db.example.com", Ports: []int32{5432}}}}}, "must be a CIDR"},
		{"external egress /0", extEgress("0.0.0.0/0", 5432), "/0"},
		{"external egress ipv6 /0", extEgress("::/0", 5432), "/0"},
		{"external egress link-local", extEgress("169.254.169.254/32", 80), "link-local"},
		{"external egress containing link-local", extEgress("169.0.0.0/8", 80), "link-local"},
		{"external egress ipv6 link-local", extEgress("fe80::/64", 80), "link-local"},
		{"external egress loopback", extEgress("127.0.0.1/32", 80), "loopback"},
		{"external egress containing loopback", extEgress("127.0.0.0/7", 80), "loopback"},
		{"external egress ipv6 loopback", extEgress("::1/128", 80), "loopback"},
		{"external egress ipv4-mapped", extEgress("::ffff:10.0.0.0/104", 80), "must be a CIDR"},
		{"external egress containing ipv4-mapped", extEgress("::/64", 80), "mapped"},
		{"external egress port 0", extEgress("10.0.0.0/8", 0), "greater than or equal to 1"},
		{"external egress port too big", extEgress("10.0.0.0/8", 65536), "less than or equal to 65535"},
		{"negative statementTimeout", v1.DependencyClassSpec{Type: v1.DependencyTypePostgres, Postgres: &v1.PostgresClassSpec{ClusterName: "c", ClusterNamespace: "n", StatementTimeout: &metav1.Duration{Duration: -time.Second}}}, "at least 1ms"},
		{"1ms lockTimeout ok", v1.DependencyClassSpec{Type: v1.DependencyTypePostgres, Postgres: &v1.PostgresClassSpec{ClusterName: "c", ClusterNamespace: "n", LockTimeout: &metav1.Duration{Duration: time.Millisecond}}}, ""},
		{"external egress without ports", v1.DependencyClassSpec{Type: v1.DependencyTypeExternal, External: &v1.ExternalClassSpec{SecretName: "s", SecretNamespace: "n",
			Egress: []v1.ExternalEgress{{CIDR: "10.0.0.0/8"}}}}, "ports"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			check(t, &v1.DependencyClass{ObjectMeta: metav1.ObjectMeta{GenerateName: "dc-"}, Spec: tc.spec}, tc.wantErr)
		})
	}
}

func TestPostgresDirectClass(t *testing.T) {
	needEnv(t)
	conn := &v1.PostgresConnection{SecretName: "admin", SecretNamespace: "n"}
	eg := []v1.ExternalEgress{{CIDR: "10.0.0.0/8", Ports: []int32{5432}}}
	pg := func(f func(*v1.PostgresClassSpec)) v1.DependencyClassSpec {
		s := &v1.PostgresClassSpec{}
		f(s)
		return v1.DependencyClassSpec{Type: v1.DependencyTypePostgres, Postgres: s}
	}
	tests := []struct {
		name    string
		spec    v1.DependencyClassSpec
		wantErr string
	}{
		{"direct ok", pg(func(s *v1.PostgresClassSpec) { s.Connection, s.Egress = conn, eg }), ""},
		{"cnpg ok", pg(func(s *v1.PostgresClassSpec) { s.ClusterName, s.ClusterNamespace = "c", "n" }), ""},
		{"both set", pg(func(s *v1.PostgresClassSpec) {
			s.Connection, s.Egress, s.ClusterName, s.ClusterNamespace = conn, eg, "c", "n"
		}), "exactly one of connection"},
		{"neither set", pg(func(*v1.PostgresClassSpec) {}), "exactly one of connection"},
		{"only clusterName", pg(func(s *v1.PostgresClassSpec) { s.ClusterName = "c" }), "set together"},
		{"only clusterNamespace", pg(func(s *v1.PostgresClassSpec) { s.ClusterNamespace = "n" }), "set together"},
		{"direct without egress", pg(func(s *v1.PostgresClassSpec) { s.Connection = conn }), "egress"},
		{"cnpg with egress", pg(func(s *v1.PostgresClassSpec) { s.ClusterName, s.ClusterNamespace, s.Egress = "c", "n", eg }), "egress is only valid with connection"},
		{"direct with pooler", pg(func(s *v1.PostgresClassSpec) { s.Connection, s.Egress, s.PoolerServiceName = conn, eg, "p" }), "poolerServiceName"},
		{"direct empty secretName", pg(func(s *v1.PostgresClassSpec) {
			s.Connection, s.Egress = &v1.PostgresConnection{SecretNamespace: "n"}, eg
		}), "secretName"},
		{"direct bad egress", pg(func(s *v1.PostgresClassSpec) {
			s.Connection, s.Egress = conn, []v1.ExternalEgress{{CIDR: "0.0.0.0/0", Ports: []int32{5432}}}
		}), "/0"},
		{"direct 17 egress", pg(func(s *v1.PostgresClassSpec) { s.Connection, s.Egress = conn, slices.Repeat(eg, 17) }), "17"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			check(t, &v1.DependencyClass{ObjectMeta: metav1.ObjectMeta{GenerateName: "dc-"}, Spec: tc.spec}, tc.wantErr)
		})
	}
}

func extEgress(cidr string, port int32) v1.DependencyClassSpec {
	return v1.DependencyClassSpec{Type: v1.DependencyTypeExternal, External: &v1.ExternalClassSpec{
		SecretName: "s", SecretNamespace: "n", Egress: []v1.ExternalEgress{{CIDR: cidr, Ports: []int32{port}}}}}
}

func comp(name string, needs ...string) v1.SystemComponent {
	return v1.SystemComponent{Name: name, Repo: "acme/" + name, ChartPath: "chart", Image: "ghcr.io/acme/" + name, DefaultRef: "main", Needs: needs}
}

func mod(c v1.SystemComponent, f func(*v1.SystemComponent)) v1.SystemComponent {
	f(&c)
	return c
}

func dep(name, def string, allowed ...string) v1.SystemDependency {
	return v1.SystemDependency{Name: name, Type: v1.DependencyTypePostgres, DefaultClass: def, AllowedClasses: allowed}
}

func sys(c v1.SystemComponent) v1.SystemSpec {
	return v1.SystemSpec{Components: []v1.SystemComponent{c}}
}

func TestSystem(t *testing.T) {
	needEnv(t)
	var cs33 []v1.SystemComponent
	var ds17 []v1.SystemDependency
	for i := range 33 {
		cs33 = append(cs33, comp(fmt.Sprintf("c%d", i)))
	}
	for i := range 17 {
		ds17 = append(ds17, dep(fmt.Sprintf("d%d", i), "a", "a"))
	}
	tests := []struct {
		name    string
		spec    v1.SystemSpec
		wantErr string
	}{
		{"ok", v1.SystemSpec{Components: []v1.SystemComponent{comp("api", "pg")}, Dependencies: []v1.SystemDependency{dep("pg", "a", "a", "b")}}, ""},
		{"default not allowed", v1.SystemSpec{Dependencies: []v1.SystemDependency{dep("pg", "z", "a")}}, "defaultClass must be in allowedClasses"},
		{"needs unknown dependency", v1.SystemSpec{Components: []v1.SystemComponent{comp("api", "nope")}, Dependencies: []v1.SystemDependency{dep("pg", "a", "a")}}, "must name an entry in dependencies"},
		{"repo without owner", sys(mod(comp("api"), func(c *v1.SystemComponent) { c.Repo = "acme" })), "should match"},
		{"repo with spaces", sys(mod(comp("api"), func(c *v1.SystemComponent) { c.Repo = "acme/a b" })), "should match"},
		{"repo owner dotdot", sys(mod(comp("api"), func(c *v1.SystemComponent) { c.Repo = "../api" })), "repo parts must not be"},
		{"repo name dot", sys(mod(comp("api"), func(c *v1.SystemComponent) { c.Repo = "acme/." })), "repo parts must not be"},
		{"repo with dots inside ok", sys(mod(comp("api"), func(c *v1.SystemComponent) { c.Repo = "acme/api.v2" })), ""},
		{"empty repo", sys(mod(comp("api"), func(c *v1.SystemComponent) { c.Repo = "" })), "should be at least 1"},
		{"empty chartPath", sys(mod(comp("api"), func(c *v1.SystemComponent) { c.ChartPath = "" })), "should be at least 1"},
		{"empty image", sys(mod(comp("api"), func(c *v1.SystemComponent) { c.Image = "" })), "should be at least 1"},
		{"empty defaultRef", sys(mod(comp("api"), func(c *v1.SystemComponent) { c.DefaultRef = "" })), "should be at least 1"},
		{"absolute chartPath", sys(mod(comp("api"), func(c *v1.SystemComponent) { c.ChartPath = "/etc" })), "path must be relative"},
		{"dotdot chartPath", sys(mod(comp("api"), func(c *v1.SystemComponent) { c.ChartPath = "a/../b" })), "path must be relative"},
		{"image with tag", sys(mod(comp("api"), func(c *v1.SystemComponent) { c.Image = "ghcr.io/acme/api:v1" })), "without tag or digest"},
		{"image with digest", sys(mod(comp("api"), func(c *v1.SystemComponent) { c.Image = "ghcr.io/acme/api@" + dig })), "without tag or digest"},
		{"image with registry port ok", sys(mod(comp("api"), func(c *v1.SystemComponent) { c.Image = "localhost:5000/acme/api" })), ""},
		{"extraImages repeats image", sys(mod(comp("api"), func(c *v1.SystemComponent) { c.ExtraImages = []string{c.Image} })), "must not repeat image"},
		{"extraImages with tag", sys(mod(comp("api"), func(c *v1.SystemComponent) { c.ExtraImages = []string{"ghcr.io/a/b:1"} })), "without tag or digest"},
		{"extraImages with digest", sys(mod(comp("api"), func(c *v1.SystemComponent) { c.ExtraImages = []string{"ghcr.io/a/b@" + dig} })), "without tag or digest"},
		{"extraImages empty entry", sys(mod(comp("api"), func(c *v1.SystemComponent) { c.ExtraImages = []string{""} })), "should be at least 1"},
		{"uppercase component name", sys(comp("API")), "should match"},
		{"uppercase dependency name", v1.SystemSpec{Dependencies: []v1.SystemDependency{dep("PG", "a", "a")}}, "should match"},
		{"empty defaultClass", v1.SystemSpec{Dependencies: []v1.SystemDependency{dep("pg", "", "a")}}, "should be at least 1"},
		{"duplicate component", v1.SystemSpec{Components: []v1.SystemComponent{comp("api"), comp("api")}}, "Duplicate value"},
		{"duplicate dependency", v1.SystemSpec{Dependencies: []v1.SystemDependency{dep("pg", "a", "a"), dep("pg", "a", "a")}}, "Duplicate value"},
		{"33 components", v1.SystemSpec{Components: cs33}, "must have at most 32"},
		{"32 components ok", v1.SystemSpec{Components: cs33[:32]}, ""},
		{"17 dependencies", v1.SystemSpec{Dependencies: ds17}, "must have at most 16"},
		{"16 dependencies ok", v1.SystemSpec{Dependencies: ds17[:16]}, ""},
	}
	ns := newNS(t)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			check(t, &v1.System{ObjectMeta: metav1.ObjectMeta{GenerateName: "s-", Namespace: ns}, Spec: tc.spec}, tc.wantErr)
		})
	}
}

func TestEnvironment(t *testing.T) {
	needEnv(t)
	one := func(c v1.ComponentOverride) v1.EnvironmentSpec {
		return v1.EnvironmentSpec{SystemName: "s", Components: map[string]v1.ComponentOverride{"api": c}}
	}
	ttl := func(h int) v1.EnvironmentSpec {
		return v1.EnvironmentSpec{SystemName: "s", TTL: &metav1.Duration{Duration: time.Duration(h) * time.Hour}}
	}
	tests := []struct {
		name    string
		spec    v1.EnvironmentSpec
		wantErr string
	}{
		{"commit ok", one(v1.ComponentOverride{Commit: sha40, ImageDigest: dig}), ""},
		{"ref ok", one(v1.ComponentOverride{Ref: "main"}), ""},
		{"pr ok", one(v1.ComponentOverride{PullRequest: ptr.To[int32](7)}), ""},
		{"empty override ok", one(v1.ComponentOverride{}), ""},
		{"commit and ref", one(v1.ComponentOverride{Commit: sha40, Ref: "main"}), "at most one of"},
		{"ref and pr", one(v1.ComponentOverride{Ref: "main", PullRequest: ptr.To[int32](1)}), "at most one of"},
		{"all three", one(v1.ComponentOverride{Commit: sha40, Ref: "main", PullRequest: ptr.To[int32](1)}), "at most one of"},
		{"short commit", one(v1.ComponentOverride{Commit: "abc123"}), "should match"},
		{"upper-case commit", one(v1.ComponentOverride{Commit: strings.ToUpper(sha40)}), "should match"},
		{"bad digest", one(v1.ComponentOverride{Commit: sha40, ImageDigest: "sha256:abc"}), "should match"},
		{"digest without commit", one(v1.ComponentOverride{ImageDigest: dig}), ""},
		{"digest with ref", one(v1.ComponentOverride{Ref: "main", ImageDigest: dig}), ""},
		{"pr zero", one(v1.ComponentOverride{PullRequest: ptr.To[int32](0)}), "greater than or equal to 1"},
		{"ttl zero", ttl(0), "ttl must be positive"},
		{"ttl negative", ttl(-1), "ttl must be positive"},
		{"ttl 1h ok", ttl(1), ""},
		{"bad component key", v1.EnvironmentSpec{SystemName: "s", Components: map[string]v1.ComponentOverride{"Bad_Key": {}}}, "keys must be DNS labels"},
		{"long component key", v1.EnvironmentSpec{SystemName: "s", Components: map[string]v1.ComponentOverride{strings.Repeat("a", 64): {}}}, "keys must be DNS labels"},
		{"bad dependency key", v1.EnvironmentSpec{SystemName: "s", Dependencies: map[string]v1.DependencyBinding{"-x": {ClassName: "c"}}}, "keys must be DNS labels"},
		{"dependency ok", v1.EnvironmentSpec{SystemName: "s", Dependencies: map[string]v1.DependencyBinding{"pg": {ClassName: "c"}}}, ""},
		{"ttl max ok", ttl(720), ""},
		{"ttl too long", ttl(721), "ttl must be at most 720h"},
		{"bad trust", v1.EnvironmentSpec{SystemName: "s", Trust: "Maybe"}, "Unsupported value"},
		{"untrusted", v1.EnvironmentSpec{SystemName: "s", Trust: v1.TrustUntrusted}, "Untrusted is not supported in v0.1"},
		{"trusted ok", v1.EnvironmentSpec{SystemName: "s", Trust: v1.TrustTrusted}, ""},
		{"long className", v1.EnvironmentSpec{SystemName: "s", Dependencies: map[string]v1.DependencyBinding{"pg": {ClassName: strings.Repeat("c", 254)}}}, "Too long"},
	}
	ns := newNS(t)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			check(t, &v1.Environment{ObjectMeta: metav1.ObjectMeta{GenerateName: "e-", Namespace: ns}, Spec: tc.spec}, tc.wantErr)
		})
	}
}

func TestEnvironmentImmutableFields(t *testing.T) {
	needEnv(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name, want string
		mutate     func(*v1.Environment)
	}{
		{"systemName", "systemName is immutable", func(e *v1.Environment) { e.Spec.SystemName = "other" }},
		{"trust", "trust is immutable", func(e *v1.Environment) { e.Spec.Trust = v1.TrustUntrusted }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &v1.Environment{ObjectMeta: metav1.ObjectMeta{GenerateName: "e-", Namespace: newNS(t)}, Spec: v1.EnvironmentSpec{SystemName: "s"}}
			check(t, e, "")
			tc.mutate(e)
			if err := k8s.Update(ctx, e); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
	t.Run("ttl mutable", func(t *testing.T) {
		e := &v1.Environment{ObjectMeta: metav1.ObjectMeta{GenerateName: "e-", Namespace: newNS(t)}, Spec: v1.EnvironmentSpec{SystemName: "s"}}
		check(t, e, "")
		e.Spec.TTL = &metav1.Duration{Duration: time.Hour}
		if err := k8s.Update(ctx, e); err != nil {
			t.Fatal(err)
		}
	})
}

func TestEnvironmentTrustDefault(t *testing.T) {
	needEnv(t)
	e := &v1.Environment{ObjectMeta: metav1.ObjectMeta{GenerateName: "e-", Namespace: newNS(t)}, Spec: v1.EnvironmentSpec{SystemName: "s"}}
	check(t, e, "")
	if e.Spec.Trust != v1.TrustTrusted {
		t.Fatalf("trust = %q, want Trusted", e.Spec.Trust)
	}
}

func TestEnvironmentRevision(t *testing.T) {
	needEnv(t)
	rev := func() *v1.EnvironmentRevision {
		return &v1.EnvironmentRevision{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "r-", Namespace: newNS(t)},
			Spec: v1.EnvironmentRevisionSpec{
				EnvironmentName: "e", Trust: v1.TrustTrusted, Hash: strings.Repeat("a", 64),
				Components: []v1.RevisionComponent{{
					Name:        "api",
					ChartSource: v1.ChartSource{Repo: "acme/api", Commit: sha40, Path: "chart"},
					Image:       v1.RevisionImage{Repository: "ghcr.io/acme/api", Digest: dig},
				}},
			},
		}
	}
	for _, tc := range []struct {
		name   string
		mutate func(*v1.EnvironmentRevision)
		want   string
	}{
		{"empty repo", func(r *v1.EnvironmentRevision) { r.Spec.Components[0].ChartSource.Repo = "" }, "should be at least 1"},
		{"repo without owner", func(r *v1.EnvironmentRevision) { r.Spec.Components[0].ChartSource.Repo = "acme" }, "should match"},
		{"empty path", func(r *v1.EnvironmentRevision) { r.Spec.Components[0].ChartSource.Path = "" }, "should be at least 1"},
		{"absolute path", func(r *v1.EnvironmentRevision) { r.Spec.Components[0].ChartSource.Path = "/x" }, "path must be relative"},
		{"dotdot path", func(r *v1.EnvironmentRevision) { r.Spec.Components[0].ChartSource.Path = "../x" }, "path must be relative"},
		{"archive valuesFiles dotdot", func(r *v1.EnvironmentRevision) {
			r.Spec.Components[0].ChartSource.Archive = &v1.ChartArchive{URL: "https://x.io/c.tgz", Digest: "sha256:" + strings.Repeat("a", 64), ValuesFiles: []string{"../x"}}
		}, "paths must be relative"},
		{"archive templateFiles empty entry", func(r *v1.EnvironmentRevision) {
			r.Spec.Components[0].ChartSource.Archive = &v1.ChartArchive{URL: "https://x.io/c.tgz", Digest: "sha256:" + strings.Repeat("a", 64), TemplateFiles: []string{""}}
		}, "should be at least 1"},
		{"empty image repository", func(r *v1.EnvironmentRevision) { r.Spec.Components[0].Image.Repository = "" }, "should be at least 1"},
		{"image repository with tag", func(r *v1.EnvironmentRevision) { r.Spec.Components[0].Image.Repository = "ghcr.io/a/b:v1" }, "without tag or digest"},
		{"bad component name", func(r *v1.EnvironmentRevision) { r.Spec.Components[0].Name = "Api" }, "should match"},
		{"empty trust", func(r *v1.EnvironmentRevision) { r.Spec.Trust = "" }, "Unsupported value"},
		{"empty className", func(r *v1.EnvironmentRevision) {
			r.Spec.Dependencies = []v1.RevisionDependency{{Name: "pg", ClassName: "", BindingSecretName: "b"}}
		}, "should be at least 1"},
		{"empty bindingSecretName", func(r *v1.EnvironmentRevision) {
			r.Spec.Dependencies = []v1.RevisionDependency{{Name: "pg", ClassName: "c", BindingSecretName: ""}}
		}, "should be at least 1"},
		{"bad dependency name", func(r *v1.EnvironmentRevision) {
			r.Spec.Dependencies = []v1.RevisionDependency{{Name: "PG", ClassName: "c", BindingSecretName: "b"}}
		}, "should match"},
		{"dependency ok", func(r *v1.EnvironmentRevision) {
			r.Spec.Dependencies = []v1.RevisionDependency{{Name: "pg", ClassName: "c", BindingSecretName: "b"}}
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := rev()
			tc.mutate(r)
			check(t, r, tc.want)
		})
	}
	t.Run("bad hash", func(t *testing.T) {
		r := rev()
		r.Spec.Hash = "xyz"
		check(t, r, "should match")
	})
	t.Run("bad commit", func(t *testing.T) {
		r := rev()
		r.Spec.Components[0].ChartSource.Commit = "main"
		check(t, r, "should match")
	})
	t.Run("bad digest", func(t *testing.T) {
		r := rev()
		r.Spec.Components[0].Image.Digest = "latest"
		check(t, r, "should match")
	})
	t.Run("spec immutable", func(t *testing.T) {
		r := rev()
		check(t, r, "")
		r.Spec.Components[0].ChartSource.Path = "other"
		err := k8s.Update(context.Background(), r)
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec is immutable") {
			t.Fatalf("want immutable rejection, got %v", err)
		}
	})
	t.Run("metadata mutable", func(t *testing.T) {
		r := rev()
		check(t, r, "")
		r.Labels = map[string]string{"k": "v"}
		if err := k8s.Update(context.Background(), r); err != nil {
			t.Fatalf("label update rejected: %v", err)
		}
	})
}

func TestChartPolicy(t *testing.T) {
	needEnv(t)
	sel := v1.ChartPolicySelector{Namespaces: []string{"team"}}
	bindable := func(n ...string) v1.ChartPolicySpec {
		return v1.ChartPolicySpec{Selector: sel, AllowKinds: []v1.ChartKind{"RoleBinding"}, CeilingClusterRole: "stackyard-ceiling-x", BindableClusterRoles: n}
	}
	tests := []struct {
		name    string
		spec    v1.ChartPolicySpec
		wantErr string
	}{
		{"full ok", v1.ChartPolicySpec{Selector: sel, AllowKinds: []v1.ChartKind{"ServiceAccount", "Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding"}, CeilingClusterRole: "stackyard-ceiling-x"}, ""},
		{"serviceaccount alone needs no ceiling", v1.ChartPolicySpec{Selector: sel, AllowKinds: []v1.ChartKind{"ServiceAccount"}}, ""},
		{"systems narrowing ok", v1.ChartPolicySpec{Selector: v1.ChartPolicySelector{Namespaces: []string{"team"}, Systems: []string{"shop"}}, AllowKinds: []v1.ChartKind{"Role"}, CeilingClusterRole: "stackyard-ceiling-x"}, ""},
		{"role needs ceiling", v1.ChartPolicySpec{Selector: sel, AllowKinds: []v1.ChartKind{"Role"}}, "ceilingClusterRole is required"},
		{"rolebinding needs ceiling", v1.ChartPolicySpec{Selector: sel, AllowKinds: []v1.ChartKind{"RoleBinding"}}, "ceilingClusterRole is required"},
		{"clusterrole needs ceiling", v1.ChartPolicySpec{Selector: sel, AllowKinds: []v1.ChartKind{"ClusterRole"}}, "ceilingClusterRole is required"},
		{"clusterrolebinding needs ceiling", v1.ChartPolicySpec{Selector: sel, AllowKinds: []v1.ChartKind{"ClusterRoleBinding", "ServiceAccount"}}, "ceilingClusterRole is required"},
		{"ceiling prefix", v1.ChartPolicySpec{Selector: sel, AllowKinds: []v1.ChartKind{"Role"}, CeilingClusterRole: "cluster-admin"}, "must start with stackyard-ceiling-"},
		{"ceiling prefix even when unneeded", v1.ChartPolicySpec{Selector: sel, AllowKinds: []v1.ChartKind{"ServiceAccount"}, CeilingClusterRole: "admin"}, "must start with stackyard-ceiling-"},
		{"ceiling is only the prefix", v1.ChartPolicySpec{Selector: sel, AllowKinds: []v1.ChartKind{"Role"}, CeilingClusterRole: "stackyard-ceiling-"}, "ceilingClusterRole"},
		{"ceiling not a DNS subdomain", v1.ChartPolicySpec{Selector: sel, AllowKinds: []v1.ChartKind{"Role"}, CeilingClusterRole: "stackyard-ceiling-Bad_Name"}, "ceilingClusterRole"},
		{"ceiling ends with a dash", v1.ChartPolicySpec{Selector: sel, AllowKinds: []v1.ChartKind{"Role"}, CeilingClusterRole: "stackyard-ceiling-x-"}, "ceilingClusterRole"},
		{"ceiling on a serviceaccount-only policy", v1.ChartPolicySpec{Selector: sel, AllowKinds: []v1.ChartKind{"ServiceAccount"}, CeilingClusterRole: "stackyard-ceiling-x"}, "must not be set when only ServiceAccount"},
		{"empty namespace name", v1.ChartPolicySpec{Selector: v1.ChartPolicySelector{Namespaces: []string{""}}, AllowKinds: []v1.ChartKind{"ServiceAccount"}}, "at least 1 chars"},
		{"too many namespaces", v1.ChartPolicySpec{Selector: v1.ChartPolicySelector{Namespaces: manyNames(65)}, AllowKinds: []v1.ChartKind{"ServiceAccount"}}, "at most 64"},
		{"too many systems", v1.ChartPolicySpec{Selector: v1.ChartPolicySelector{Namespaces: []string{"a"}, Systems: manyNames(65)}, AllowKinds: []v1.ChartKind{"ServiceAccount"}}, "at most 64"},
		{"unknown kind", v1.ChartPolicySpec{Selector: sel, AllowKinds: []v1.ChartKind{"CustomResourceDefinition"}}, "Unsupported value"},
		{"no kinds", v1.ChartPolicySpec{Selector: sel, AllowKinds: []v1.ChartKind{}}, "at least one of allowKinds or customKinds"},
		{"custom kind ok", v1.ChartPolicySpec{Selector: sel, CustomKinds: []v1.CustomKind{ck("external-secrets.io/v1/ExternalSecret")}, CeilingClusterRole: "stackyard-ceiling-x"}, ""},
		{"custom x-k8s.io ok", v1.ChartPolicySpec{Selector: sel, CustomKinds: []v1.CustomKind{ck("cluster.x-k8s.io/v1beta1/Machine")}, CeilingClusterRole: "stackyard-ceiling-x"}, ""},
		{"custom with serviceaccount ok", v1.ChartPolicySpec{Selector: sel, AllowKinds: []v1.ChartKind{"ServiceAccount"}, CustomKinds: []v1.CustomKind{ck("traefik.io/v1alpha1/IngressRoute")}, CeilingClusterRole: "stackyard-ceiling-x"}, ""},
		{"custom needs ceiling", v1.ChartPolicySpec{Selector: sel, CustomKinds: []v1.CustomKind{ck("traefik.io/v1alpha1/IngressRoute")}}, "ceilingClusterRole is required when customKinds"},
		{"custom core group", v1.ChartPolicySpec{Selector: sel, CustomKinds: []v1.CustomKind{ck("v1/Pod")}, CeilingClusterRole: "stackyard-ceiling-x"}, "customKinds[0].kind"},
		{"custom dotless group", v1.ChartPolicySpec{Selector: sel, CustomKinds: []v1.CustomKind{ck("apps/v1/Deployment")}, CeilingClusterRole: "stackyard-ceiling-x"}, "customKinds[0].kind"},
		{"custom built-in group", v1.ChartPolicySpec{Selector: sel, CustomKinds: []v1.CustomKind{ck("networking.k8s.io/v1/Ingress")}, CeilingClusterRole: "stackyard-ceiling-x"}, "built-in Kubernetes API groups"},
		{"custom bare k8s.io", v1.ChartPolicySpec{Selector: sel, CustomKinds: []v1.CustomKind{ck("k8s.io/v1/Thing")}, CeilingClusterRole: "stackyard-ceiling-x"}, "built-in Kubernetes API groups"},
		{"custom kubernetes.io group", v1.ChartPolicySpec{Selector: sel, CustomKinds: []v1.CustomKind{ck("policy.kubernetes.io/v1/Thing")}, CeilingClusterRole: "stackyard-ceiling-x"}, "built-in Kubernetes API groups"},
		{"custom stackyard group", v1.ChartPolicySpec{Selector: sel, CustomKinds: []v1.CustomKind{ck("stackyard.dev/v1alpha1/Environment")}, CeilingClusterRole: "stackyard-ceiling-x"}, "stackyard.dev kinds cannot be allowed"},
		{"custom lowercase kind", v1.ChartPolicySpec{Selector: sel, CustomKinds: []v1.CustomKind{ck("traefik.io/v1alpha1/ingressroute")}, CeilingClusterRole: "stackyard-ceiling-x"}, "customKinds[0].kind"},
		{"custom duplicate kind", v1.ChartPolicySpec{Selector: sel, CustomKinds: []v1.CustomKind{ck("traefik.io/v1alpha1/IngressRoute"), ck("traefik.io/v1alpha1/IngressRoute")}, CeilingClusterRole: "stackyard-ceiling-x"}, "Duplicate value"},
		{"custom no rules", v1.ChartPolicySpec{Selector: sel, CustomKinds: []v1.CustomKind{{Kind: "traefik.io/v1alpha1/IngressRoute"}}, CeilingClusterRole: "stackyard-ceiling-x"}, "rules"},
		{"custom empty list", v1.ChartPolicySpec{Selector: sel, AllowKinds: []v1.ChartKind{"Role"}, CustomKinds: []v1.CustomKind{}, CeilingClusterRole: "stackyard-ceiling-x"}, ""},
		{"bindable ok", v1.ChartPolicySpec{Selector: sel, AllowKinds: []v1.ChartKind{"RoleBinding"}, CeilingClusterRole: "stackyard-ceiling-x", BindableClusterRoles: []string{"agones-sdk", "team.gs-allocate"}}, ""},
		{"bindable cluster-admin", bindable("cluster-admin"), "must not be a reserved name"},
		{"bindable admin", bindable("admin"), "must not be a reserved name"},
		{"bindable edit", bindable("edit"), "must not be a reserved name"},
		{"bindable system:", bindable("system:controller:x"), "bindableClusterRoles"},
		{"bindable stackyard-", bindable("stackyard-env-apply"), "must not be a reserved name"},
		{"bindable ceiling suffix", bindable("sy-12345678-a-ceiling"), "must not be a reserved name"},
		{"bindable rbac-writer suffix", bindable("sy-12345678-a-rbac-writer"), "must not be a reserved name"},
		{"bindable not a DNS name", bindable("Bad_Name"), "bindableClusterRoles"},
		{"bindable duplicate", bindable("a", "a"), "Duplicate value"},
		{"bindable too many", bindable(manyNames(17)...), "bindableClusterRoles"},
		{"no namespaces", v1.ChartPolicySpec{Selector: v1.ChartPolicySelector{Namespaces: []string{}}, AllowKinds: []v1.ChartKind{"ServiceAccount"}}, "at least 1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			check(t, &v1.ChartPolicy{ObjectMeta: metav1.ObjectMeta{GenerateName: "cp-"}, Spec: tc.spec}, tc.wantErr)
		})
	}
}

// IsCustomGroup (used by the controller) must agree with the CRD's CEL.
func TestIsCustomGroupMatchesCRD(t *testing.T) {
	needEnv(t)
	sel := v1.ChartPolicySelector{Namespaces: []string{"team"}}
	for _, g := range []string{"foo.x-k8s.io", "x-k8s.io", "evilk8s.io", "a.k8s.io", "k8s.io", "a.kubernetes.io", "stackyard.dev", "x.stackyard.dev", "example.com", "apps"} {
		t.Run(g, func(t *testing.T) {
			p := &v1.ChartPolicy{ObjectMeta: metav1.ObjectMeta{GenerateName: "cp-"}, Spec: v1.ChartPolicySpec{
				Selector: sel, CustomKinds: []v1.CustomKind{ck(g + "/v1/Thing")}, CeilingClusterRole: "stackyard-ceiling-x",
			}}
			err := k8s.Create(context.Background(), p)
			if err == nil {
				_ = k8s.Delete(context.Background(), p)
			} else if !apierrors.IsInvalid(err) {
				t.Fatal(err)
			}
			if accepted := err == nil; v1.IsCustomGroup(g) != accepted {
				t.Fatalf("IsCustomGroup(%q) = %v but the API server accepted = %v (%v)", g, v1.IsCustomGroup(g), accepted, err)
			}
		})
	}
}

// ck is a CustomKind with one trivially true rule.
func ck(kind string) v1.CustomKind {
	return v1.CustomKind{Kind: kind, Rules: []v1.CustomKindRule{{Expression: "true", Message: "always"}}}
}

func manyNames(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("n%d", i)
	}
	return out
}
