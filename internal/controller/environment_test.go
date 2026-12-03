package controller

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/apply"
	"github.com/hotpathsystems/stackyard/internal/github"
	"github.com/hotpathsystems/stackyard/internal/render"
	"github.com/hotpathsystems/stackyard/internal/resolve"
)

const (
	commitGood    = "1111111111111111111111111111111111111111"
	commitSlim    = "2222222222222222222222222222222222222222" // good chart without the Service
	commitRole    = "3333333333333333333333333333333333333333" // renders a ClusterRole
	commitSymlink = "8888888888888888888888888888888888888888" // tarball containing a symlink
	digest        = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

var (
	k8s       client.Client
	testRest  *rest.Config
	scheme    *runtime.Scheme
	charts    = &chartServer{tarballs: map[string][]byte{}}
	chartAt   string
	chartRole rbacv1.ClusterRole
)

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		return m.Run() // tests skip visibly via needEnv
	}
	srv := httptest.NewServer(charts)
	defer srv.Close()
	chartAt = srv.URL

	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases"), filepath.Join("testdata", "crds")},
		ErrorIfCRDPathMissing: true,
	}
	restCfg, err := env.Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start envtest:", err)
		return 1
	}
	defer func() { _ = env.Stop() }()
	testRest = restCfg

	scheme = runtime.NewScheme()
	if err := errors.Join(corev1.AddToScheme(scheme), appsv1.AddToScheme(scheme), batchv1.AddToScheme(scheme),
		networkingv1.AddToScheme(scheme), rbacv1.AddToScheme(scheme), authorizationv1.AddToScheme(scheme), v1.AddToScheme(scheme)); err != nil {
		fmt.Fprintln(os.Stderr, "scheme:", err)
		return 1
	}
	k8s, err = client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintln(os.Stderr, "client:", err)
		return 1
	}
	// The real ClusterRole, so impersonated applies are authorised exactly as in a cluster.
	var role rbacv1.ClusterRole
	b, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "env-apply-clusterrole.yaml"))
	if err == nil {
		err = yaml.UnmarshalStrict(b, &role)
	}
	if err == nil {
		err = k8s.Create(context.Background(), &role)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "env-apply ClusterRole:", err)
		return 1
	}
	chartRole = role

	charts.setRaw(commitSymlink, tarballWithSymlink())
	for commit, files := range map[string]map[string][]byte{
		commitGood: chartFiles(nil, "good"),
		commitSlim: withoutService(chartFiles(nil, "good")),
		commitRole: chartFiles(nil, "clusterrole"),
	} {
		charts.set(commit, files)
	}
	return m.Run()
}

// chartServer serves GitHub-style tarballs keyed by commit.
type chartServer struct {
	mu       sync.Mutex
	tarballs map[string][]byte
	hits     map[string]int // tarball requests by commit
}

// fetches is how many times the tarball of commit has been requested.
func (s *chartServer) fetches(commit string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[commit]
}

// Commits that make the fake GitHub misbehave.
const (
	commitRateLimited  = "5555555555555555555555555555555555555555"
	commitUnauthorized = "6666666666666666666666666666666666666666"
	commitServerError  = "7777777777777777777777777777777777777777"
)

func (s *chartServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/") // repos/<o>/<r>/tarball/<sha>
	switch parts[len(parts)-1] {
	case commitRateLimited:
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	case commitUnauthorized:
		w.WriteHeader(http.StatusForbidden)
		return
	case commitServerError:
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	s.mu.Lock()
	if s.hits == nil {
		s.hits = map[string]int{}
	}
	s.hits[parts[len(parts)-1]]++
	b, ok := s.tarballs[parts[len(parts)-1]]
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write(b)
}

// set serves files (chart-relative) under deploy/chart in a tarball for commit.
func (s *chartServer) set(commit string, files map[string][]byte) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "acme-web-abc/", Mode: 0o755})
	for name, data := range files {
		_ = tw.WriteHeader(&tar.Header{Name: "acme-web-abc/deploy/chart/" + name, Size: int64(len(data)), Mode: 0o644, Typeflag: tar.TypeReg})
		_, _ = tw.Write(data)
	}
	_ = tw.Close()
	_ = gz.Close()
	s.mu.Lock()
	s.tarballs[commit] = buf.Bytes()
	s.mu.Unlock()
}

// chartFiles reads ../render/testdata/charts/<name>, adding a Chart.yaml.
func chartFiles(t *testing.T, name string) map[string][]byte {
	root := filepath.Join("..", "render", "testdata", "charts", name)
	files := map[string][]byte{"Chart.yaml": []byte("apiVersion: v2\nname: " + name + "\nversion: 0.1.0\n")}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(root, p)
		files[filepath.ToSlash(rel)] = b
		return err
	})
	if err != nil {
		if t != nil {
			t.Fatal(err)
		}
		panic(err)
	}
	return files
}

// withoutService drops the Service document from the good chart's template.
func withoutService(files map[string][]byte) map[string][]byte {
	t := string(files["templates/app.yaml"])
	start := strings.Index(t, "apiVersion: v1\nkind: Service")
	end := strings.Index(t, "# an empty document")
	files["templates/app.yaml"] = []byte(t[:start] + t[end:])
	return files
}

func needEnv(t *testing.T) {
	t.Helper()
	if k8s == nil {
		t.Skip("KUBEBUILDER_ASSETS is unset: run via `make test`")
	}
}

func newNS(t *testing.T) string {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "t-"}}
	if err := k8s.Create(t.Context(), ns); err != nil {
		t.Fatal(err)
	}
	return ns.Name
}

func reconciler() *EnvironmentReconciler {
	return &EnvironmentReconciler{
		Client:     k8s,
		APIReader:  k8s,
		Scheme:     scheme,
		Charts:     &github.TarballClient{BaseURL: chartAt},
		Applier:    &apply.Applier{Client: k8s, Reader: k8s, Config: testRest, Scheme: scheme},
		RESTMapper: k8s.RESTMapper(),
	}
}

// fixture creates a System (one component, optional dependency) and an
// Environment pinned to commit, in a fresh team namespace.
func fixture(t *testing.T, commit string, mutate func(*v1.System, *v1.Environment)) (*EnvironmentReconciler, *v1.Environment) {
	t.Helper()
	needEnv(t)
	ns := newNS(t)
	sys := &v1.System{
		ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: ns},
		Spec: v1.SystemSpec{Components: []v1.SystemComponent{{
			Name: "web", Repo: "acme/web", ChartPath: "deploy/chart", Image: "ghcr.io/acme/web", DefaultRef: "main",
		}}},
	}
	env := &v1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: ns},
		Spec: v1.EnvironmentSpec{SystemName: "shop", Components: map[string]v1.ComponentOverride{
			"web": {Commit: commit, ImageDigest: digest},
		}},
	}
	if mutate != nil {
		mutate(sys, env)
	}
	if err := k8s.Create(t.Context(), sys); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Create(t.Context(), env); err != nil {
		t.Fatal(err)
	}
	return reconciler(), env
}

func reconcileOnce(t *testing.T, r *EnvironmentReconciler, env *v1.Environment) (*v1.Environment, reconcile.Result, error) {
	t.Helper()
	var (
		res reconcile.Result
		err error
		got v1.Environment
	)
	// A just-created RoleBinding may not be visible to the authorizer yet; the
	// reconciler reports that as RBACPropagating and expects a retry.
	waitFor(t, "the new namespace's RBAC to propagate", func() bool {
		res, err = r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		got = v1.Environment{}
		if gerr := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &got); gerr != nil && !apierrors.IsNotFound(gerr) {
			t.Fatal(gerr)
		}
		c := meta.FindStatusCondition(got.Status.Conditions, CondDeployed)
		return c == nil || c.Reason != "RBACPropagating"
	})
	return &got, res, err
}

func condOf(env *v1.Environment, typ string) *metav1.Condition {
	return meta.FindStatusCondition(env.Status.Conditions, typ)
}

func wantCond(t *testing.T, env *v1.Environment, typ string, status metav1.ConditionStatus, reason string) *metav1.Condition {
	t.Helper()
	c := condOf(env, typ)
	if c == nil || c.Status != status || c.Reason != reason {
		t.Fatalf("condition %s = %+v, want %s/%s", typ, c, status, reason)
	}
	if c.ObservedGeneration != env.Generation {
		t.Errorf("condition %s observedGeneration = %d, want %d", typ, c.ObservedGeneration, env.Generation)
	}
	return c
}

// untrusted makes Environments read through it Untrusted. The CRD refuses to
// store that (CEL: Untrusted is not supported in v0.1), so tests of the
// controller's own defence-in-depth check cannot create such an object.
type untrusted struct{ client.Client }

func (u untrusted) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := u.Client.Get(ctx, key, obj, opts...)
	if e, ok := obj.(*v1.Environment); ok && err == nil {
		e.Spec.Trust = v1.TrustUntrusted
	}
	return err
}

// Update stores the Environment as Trusted (the only storable value) but keeps
// the caller's copy Untrusted.
func (u untrusted) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	e, ok := obj.(*v1.Environment)
	if !ok {
		return u.Client.Update(ctx, obj, opts...)
	}
	e.Spec.Trust = v1.TrustTrusted
	err := u.Client.Update(ctx, e, opts...)
	e.Spec.Trust = v1.TrustUntrusted
	return err
}

// Patch keeps the caller's copy Untrusted after the server's response (the
// finalizer is added with a metadata patch).
func (u untrusted) Patch(ctx context.Context, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
	err := u.Client.Patch(ctx, obj, p, opts...)
	if e, ok := obj.(*v1.Environment); ok {
		e.Spec.Trust = v1.TrustUntrusted
	}
	return err
}

func isTerminal(err error) bool { return errors.Is(err, reconcile.TerminalError(nil)) }

func TestDeploy(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	got, res, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}

	wantCond(t, got, CondResolved, metav1.ConditionTrue, "Resolved")
	wantCond(t, got, CondDependenciesReady, metav1.ConditionTrue, "NoDependencies")
	wantCond(t, got, CondDeployed, metav1.ConditionTrue, "Applied")
	// Deployments never become Available without a controller-manager.
	wantCond(t, got, CondReady, metav1.ConditionFalse, "WorkloadsNotAvailable")
	if res.RequeueAfter <= 0 {
		t.Errorf("RequeueAfter = %v, want > 0 while workloads are not Available", res.RequeueAfter)
	}
	if got.Status.ObservedGeneration != got.Generation {
		t.Errorf("observedGeneration = %d, want %d", got.Status.ObservedGeneration, got.Generation)
	}
	if !containsStr(got.Finalizers, Finalizer) {
		t.Errorf("finalizers = %v, want %s", got.Finalizers, Finalizer)
	}

	// Revision: expected hash and name, owned by the Environment.
	var sys v1.System
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: env.Namespace, Name: "shop"}, &sys); err != nil {
		t.Fatal(err)
	}
	want, err := resolve.Resolve(t.Context(), got, &sys, nil, resolve.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	wantName := resolve.RevisionName("alice", want.Hash)
	if got.Status.DesiredRevision != wantName || got.Status.AppliedRevision != wantName {
		t.Errorf("revisions desired=%q applied=%q, want %q", got.Status.DesiredRevision, got.Status.AppliedRevision, wantName)
	}
	var rev v1.EnvironmentRevision
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: env.Namespace, Name: wantName}, &rev); err != nil {
		t.Fatal(err)
	}
	if rev.Spec.Hash != want.Hash || !metav1.IsControlledBy(&rev, got) {
		t.Errorf("revision hash=%s controlled=%v", rev.Spec.Hash, metav1.IsControlledBy(&rev, got))
	}

	// Namespace and guardrails.
	ns := got.Status.Namespace
	if ns != apply.NamespaceName(got.UID, "alice") {
		t.Fatalf("status.namespace = %q", ns)
	}
	var nsObj corev1.Namespace
	if err := k8s.Get(t.Context(), types.NamespacedName{Name: ns}, &nsObj); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"pod-security.kubernetes.io/enforce":         "restricted",
		"pod-security.kubernetes.io/enforce-version": "latest",
		apply.LabelEnvUID:                            string(got.UID),
		apply.LabelEnv:                               env.Namespace + ".alice",
	} {
		if nsObj.Labels[k] != v {
			t.Errorf("namespace label %s = %q, want %q", k, nsObj.Labels[k], v)
		}
	}
	for _, n := range []string{"default-deny", "allow-same-namespace", "allow-dns"} {
		var np networkingv1.NetworkPolicy
		if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: n}, &np); err != nil {
			t.Errorf("NetworkPolicy %s: %v", n, err)
		}
	}
	var deny networkingv1.NetworkPolicy
	_ = k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "default-deny"}, &deny)
	if len(deny.Spec.PolicyTypes) != 2 || len(deny.Spec.Ingress) != 0 || len(deny.Spec.Egress) != 0 {
		t.Errorf("default-deny spec = %+v", deny.Spec)
	}
	var quota corev1.ResourceQuota
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "stackyard-quota"}, &quota); err != nil {
		t.Error(err)
	} else if q := quota.Spec.Hard[corev1.ResourcePods]; q.Value() != 50 {
		t.Errorf("quota pods = %v", q.String())
	}
	var lr corev1.LimitRange
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "stackyard-defaults"}, &lr); err != nil {
		t.Error(err)
	}
	var rb rbacv1.RoleBinding
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: apply.ApplyServiceAccount}, &rb); err != nil {
		t.Error(err)
	} else if rb.RoleRef.Name != apply.ApplyClusterRole {
		t.Errorf("roleRef = %+v", rb.RoleRef)
	}

	// Applied objects carry the environment label and live in the env namespace.
	for _, obj := range []client.Object{&appsv1.Deployment{}, &corev1.Service{}, &batchv1.Job{}} {
		name := map[string]string{"*v1.Deployment": "alice-web", "*v1.Service": "web", "*v1.Job": "migrate"}[fmt.Sprintf("%T", obj)]
		if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: name}, obj); err != nil {
			t.Errorf("%T %s: %v", obj, name, err)
			continue
		}
		if obj.GetLabels()[apply.LabelEnvUID] != string(got.UID) {
			t.Errorf("%T %s missing environment label: %v", obj, name, obj.GetLabels())
		}
	}
	if len(got.Status.Inventory) != 3 {
		t.Errorf("inventory = %+v, want 3 entries", got.Status.Inventory)
	}

	// A second reconcile is a no-op.
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
}

func TestPrune(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	ns := got.Status.Namespace
	first := got.Status.AppliedRevision

	got.Spec.Components["web"] = v1.ComponentOverride{Commit: commitSlim, ImageDigest: digest}
	if err := k8s.Update(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	got, _, err = reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.AppliedRevision == first || got.Status.AppliedRevision != got.Status.DesiredRevision {
		t.Errorf("applied %q, desired %q, first %q", got.Status.AppliedRevision, got.Status.DesiredRevision, first)
	}
	if len(got.Status.Inventory) != 2 {
		t.Errorf("inventory = %+v, want Deployment+Job", got.Status.Inventory)
	}
	err = k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "web"}, &corev1.Service{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("Service should be pruned, Get err = %v", err)
	}
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "alice-web"}, &appsv1.Deployment{}); err != nil {
		t.Errorf("Deployment should remain: %v", err)
	}
}

func TestRenderRejected(t *testing.T) {
	r, env := fixture(t, commitRole, nil)
	got, _, err := reconcileOnce(t, r, env)
	if !isTerminal(err) {
		t.Fatalf("err = %v, want terminal", err)
	}
	c := wantCond(t, got, CondDeployed, metav1.ConditionFalse, "RenderRejected")
	if !strings.Contains(c.Message, "ClusterRole") {
		t.Errorf("message %q should name the violation", c.Message)
	}
	wantCond(t, got, CondReady, metav1.ConditionFalse, "RenderRejected")
	if got.Status.Namespace != "" || got.Status.AppliedRevision != "" {
		t.Errorf("nothing may be applied: namespace=%q applied=%q", got.Status.Namespace, got.Status.AppliedRevision)
	}
	err = k8s.Get(t.Context(), types.NamespacedName{Name: apply.NamespaceName(got.UID, "alice")}, &corev1.Namespace{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("workload namespace must not exist, Get err = %v", err)
	}
}

func TestStatusReasons(t *testing.T) {
	const (
		terminal = "terminal" // TerminalError: no retry until the spec changes
		retry    = "retry"    // plain error: controller-runtime backs off
		requeue  = "requeue"  // nil error with RequeueAfter
	)
	tests := []struct {
		name   string
		commit string
		mutate func(*v1.System, *v1.Environment)
		cond   string
		status metav1.ConditionStatus
		reason string
		kind   string
	}{
		{"untrusted", commitGood, nil,
			CondResolved, metav1.ConditionFalse, "UntrustedNotSupported", terminal},
		{"system with dependencies but no provider", commitGood, func(s *v1.System, _ *v1.Environment) {
			ensureClass(t, "pg-stub", v1.DependencyTypePostgres)
			s.Spec.Dependencies = []v1.SystemDependency{{Name: "postgres", Type: v1.DependencyTypePostgres, DefaultClass: "pg-stub", AllowedClasses: []string{"pg-stub"}}}
		}, CondDependenciesReady, metav1.ConditionFalse, "DependencyFailed", requeue},
		{"unpinned without github client", commitGood, func(_ *v1.System, e *v1.Environment) { e.Spec.Components = nil },
			CondResolved, metav1.ConditionFalse, "ResolveFailed", retry},
		{"override names no component", commitGood, func(_ *v1.System, e *v1.Environment) {
			e.Spec.Components["nope"] = v1.ComponentOverride{Commit: commitGood}
		}, CondResolved, metav1.ConditionFalse, "UnknownOverride", requeue},
		{"missing system", commitGood, func(_ *v1.System, e *v1.Environment) { e.Spec.SystemName = "nope" },
			CondResolved, metav1.ConditionFalse, "SystemNotFound", requeue},
		{"chart commit not found", "4444444444444444444444444444444444444444", nil,
			CondDeployed, metav1.ConditionFalse, "ChartNotFound", terminal},
		{"rate limited", commitRateLimited, nil, CondDeployed, metav1.ConditionFalse, "RateLimited", requeue},
		{"unauthorized", commitUnauthorized, nil, CondDeployed, metav1.ConditionFalse, "FetchUnauthorized", terminal},
		{"github 5xx", commitServerError, nil, CondDeployed, metav1.ConditionFalse, "FetchFailed", retry},
		{"unsafe archive", commitSymlink, nil, CondDeployed, metav1.ConditionFalse, "ChartRejected", terminal},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, env := fixture(t, tc.commit, tc.mutate)
			if tc.name == "untrusted" {
				r.Client = untrusted{r.Client}
			}
			got, res, err := reconcileOnce(t, r, env)
			switch tc.kind {
			case terminal:
				if !isTerminal(err) {
					t.Fatalf("err = %v, want terminal", err)
				}
			case retry:
				if err == nil || isTerminal(err) {
					t.Fatalf("err = %v, want a retryable error", err)
				}
			case requeue:
				if err != nil || res.RequeueAfter <= 0 {
					t.Fatalf("err = %v, requeue = %v, want nil error and RequeueAfter", err, res.RequeueAfter)
				}
			}
			if tc.reason == "RateLimited" && res.RequeueAfter < 2*time.Minute {
				t.Errorf("RequeueAfter = %v, want >= Retry-After (2m)", res.RequeueAfter)
			}
			wantCond(t, got, tc.cond, tc.status, tc.reason)
			wantCond(t, got, CondReady, metav1.ConditionFalse, tc.reason)
			if got.Status.Namespace != "" {
				t.Errorf("namespace %q created for a non-deployable environment", got.Status.Namespace)
			}
			if tc.cond == CondResolved && got.Status.DesiredRevision != "" {
				t.Errorf("desiredRevision = %q, want none", got.Status.DesiredRevision)
			}
		})
	}
}

func TestTeardown(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	ns := got.Status.Namespace
	if err := k8s.Delete(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	var nsObj corev1.Namespace
	if err := k8s.Get(t.Context(), types.NamespacedName{Name: ns}, &nsObj); err != nil {
		t.Fatal(err)
	}
	if nsObj.DeletionTimestamp.IsZero() {
		t.Error("namespace deletion was not requested")
	}
	err = k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &v1.Environment{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("environment should be gone once the finalizer is removed, Get err = %v", err)
	}
}

func TestTeardownNeverDeployed(t *testing.T) {
	r, env := fixture(t, commitRole, nil)
	if _, _, err := reconcileOnce(t, r, env); !isTerminal(err) {
		t.Fatal(err)
	}
	if err := k8s.Delete(t.Context(), env); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &v1.Environment{}); !apierrors.IsNotFound(err) {
		t.Errorf("environment should be gone, Get err = %v", err)
	}
}

func TestPruneRevisionsKeepsFive(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 7 {
		rev := &v1.EnvironmentRevision{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("old-%d", i), Namespace: env.Namespace},
			Spec:       v1.EnvironmentRevisionSpec{EnvironmentName: "alice", Trust: v1.TrustTrusted, Hash: strings.Repeat("0", 64)},
		}
		if err := errors.Join(
			controllerutil.SetControllerReference(got, rev, scheme), k8s.Create(t.Context(), rev)); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.pruneRevisions(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	var list v1.EnvironmentRevisionList
	if err := k8s.List(t.Context(), &list, client.InNamespace(env.Namespace)); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != KeepRevisions {
		t.Errorf("%d revisions remain, want %d", len(list.Items), KeepRevisions)
	}
	if !hasRevision(list.Items, got.Status.AppliedRevision) {
		t.Errorf("applied revision %s was pruned", got.Status.AppliedRevision)
	}
}

func TestRevisionsToDeleteNeverPrunesProtected(t *testing.T) {
	var revs []v1.EnvironmentRevision
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 8 {
		revs = append(revs, v1.EnvironmentRevision{ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("r%d", i), CreationTimestamp: metav1.NewTime(base.Add(time.Duration(i) * time.Hour)),
		}})
	}
	// r0 is the oldest but applied: it stays and counts toward the five.
	got := revisionsToDelete(revs, 5, "r0")
	want := []string{"r3", "r2", "r1"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("delete = %v, want %v", got, want)
	}
	if got := revisionsToDelete(revs[:3], 5); len(got) != 0 {
		t.Errorf("delete = %v, want none under the cap", got)
	}
}

// The ClusterRole must grant exactly the kinds render allows (including the
// preview Ingress it allows only when turned on), with the full verb set.
func TestEnvApplyClusterRoleMatchesAllowlist(t *testing.T) {
	needEnv(t)
	want := map[string]bool{}
	for _, key := range append(slices.Collect(maps.Keys(render.AllowedKinds)), render.PreviewIngressKind) {
		i := strings.LastIndex(key, "/")
		gv, kind := key[:i], key[i+1:]
		gvk := schema.FromAPIVersionAndKind(gv, kind)
		m, err := k8s.RESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			t.Fatal(err)
		}
		want[gvk.Group+"/"+m.Resource.Resource] = true
	}
	got := map[string]bool{}
	for _, rule := range chartRole.Rules {
		if strings.Join(rule.Verbs, ",") != "get,list,watch,create,update,patch,delete" {
			t.Errorf("verbs = %v", rule.Verbs)
		}
		for _, g := range rule.APIGroups {
			for _, res := range rule.Resources {
				got[g+"/"+res] = true
			}
		}
	}
	for k := range want {
		if !got[k] {
			t.Errorf("ClusterRole is missing %s", k)
		}
	}
	for k := range got {
		if !want[k] {
			t.Errorf("ClusterRole grants %s which is not allowlisted", k)
		}
	}
}

// The impersonated client really is confined to the environment namespace and the allowlist.
func TestImpersonationIsConfined(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	cm := func(ns string) *corev1.ConfigMap {
		return &corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: ns}}
	}
	role := &rbacv1.ClusterRole{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "ClusterRole"}, ObjectMeta: metav1.ObjectMeta{Name: "x"}}
	c, err := r.Applier.ImpersonatedClient(got, got.Status.Namespace)
	if err != nil {
		t.Fatal(err)
	}
	opts := []client.PatchOption{client.FieldOwner("test"), client.ForceOwnership}
	// The RoleBinding was created moments ago: the authorizer may not have seen it yet.
	var perr error
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if perr = c.Patch(t.Context(), cm(got.Status.Namespace), client.Apply, opts...); !apierrors.IsForbidden(perr) {
			break
		}
	}
	if perr != nil {
		t.Errorf("own namespace: %v", perr)
	}
	if err := c.Patch(t.Context(), cm(env.Namespace), client.Apply, opts...); !apierrors.IsForbidden(err) {
		t.Errorf("foreign namespace err = %v, want Forbidden", err)
	}
	if err := c.Patch(t.Context(), role, client.Apply, opts...); !apierrors.IsForbidden(err) {
		t.Errorf("ClusterRole err = %v, want Forbidden", err)
	}
}

func containsStr(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func hasRevision(revs []v1.EnvironmentRevision, name string) bool {
	for _, r := range revs {
		if r.Name == name {
			return true
		}
	}
	return false
}

func tarballWithSymlink() []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "acme-web-abc/deploy/chart/evil", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func (s *chartServer) setRaw(commit string, b []byte) {
	s.mu.Lock()
	s.tarballs[commit] = b
	s.mu.Unlock()
}
