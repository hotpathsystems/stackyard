//go:build e2e

// Package e2e runs against the kind cluster made by hack/e2e-setup.sh.
package e2e

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/apply"
)

const (
	teamNS     = "e2e-team"
	mgrSA      = "system:serviceaccount:stackyard-system:stackyard-manager"
	agnhostImg = "registry.k8s.io/e2e-test-images/agnhost@sha256:99c6b4bb4a1e1df3f0b3752168c89358794d02258ebebc26bf21c29399011a85"
)

var (
	c       client.Client
	restCfg *rest.Config
	cs      kubernetes.Interface
)

func TestMain(m *testing.M) {
	kc := os.Getenv("E2E_KUBECONFIG")
	if kc == "" {
		kc = "../../bin/e2e.kubeconfig"
	}
	var err error
	cfg, err := clientcmd.BuildConfigFromFlags("", kc)
	if err != nil {
		fmt.Fprintln(os.Stderr, "kubeconfig (run hack/e2e-setup.sh):", err)
		os.Exit(1)
	}
	restCfg = cfg
	ctrl.SetLogger(logr.Discard())
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1.AddToScheme(scheme)
	if c, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if cs, err = kubernetes.NewForConfig(cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// load reads one of the examples/ manifests into obj.
func load(t *testing.T, file string, obj client.Object) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "examples", file))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict(b, obj); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
}

// eventually polls f every second until it reports done or timeout passes; an
// error from f is fatal.
func eventually(t *testing.T, timeout time.Duration, what string, f func(context.Context) (bool, error)) {
	t.Helper()
	err := wait.PollUntilContextTimeout(t.Context(), time.Second, timeout, true, f)
	if err != nil {
		t.Fatalf("waiting for %s: %v", what, err)
	}
}

// dumpOnFailure logs, if t fails, every Environment's status, Events and pod
// status in the environments' namespaces, and manager and fakegithub logs.
// Register it before any cleanup that deletes what it reads.
func dumpOnFailure(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		report := func(what string, err error) {
			if err != nil {
				t.Logf("dump: %s: %v", what, err)
			}
		}
		var envs v1.EnvironmentList
		report("list environments", c.List(ctx, &envs, client.InNamespace(teamNS)))
		for _, e := range envs.Items {
			b, _ := yaml.Marshal(e.Status)
			t.Logf("Environment %s status:\n%s", e.Name, b)
		}
		var nss corev1.NamespaceList
		report("list namespaces", c.List(ctx, &nss, client.HasLabels{"stackyard.dev/environment-uid"}))
		for _, n := range nss.Items {
			var pods corev1.PodList
			report("list pods in "+n.Name, c.List(ctx, &pods, client.InNamespace(n.Name)))
			for _, p := range pods.Items {
				b, _ := yaml.Marshal(p.Status)
				t.Logf("pod %s/%s status:\n%s", n.Name, p.Name, b)
			}
			var evs corev1.EventList
			report("list events in "+n.Name, c.List(ctx, &evs, client.InNamespace(n.Name)))
			for _, e := range evs.Items {
				t.Logf("event %s/%s: %s %s: %s", n.Name, e.InvolvedObject.Name, e.Type, e.Reason, e.Message)
			}
		}
		var dns corev1.PodList
		report("list coredns pods", c.List(ctx, &dns, client.InNamespace("kube-system"), client.MatchingLabels{"k8s-app": "kube-dns"}))
		for _, p := range dns.Items {
			b, err := cs.CoreV1().Pods(p.Namespace).GetLogs(p.Name, &corev1.PodLogOptions{TailLines: ptr.To[int64](100)}).DoRaw(ctx)
			report("logs of "+p.Name, err)
			t.Logf("%s logs:\n%s", p.Name, b)
		}
		for _, app := range []string{"stackyard-manager", "fakegithub"} {
			var pods corev1.PodList
			report("list "+app+" pods", c.List(ctx, &pods, client.InNamespace("stackyard-system"), client.MatchingLabels{"app": app}))
			for _, p := range pods.Items {
				b, err := cs.CoreV1().Pods(p.Namespace).GetLogs(p.Name, &corev1.PodLogOptions{TailLines: ptr.To[int64](200)}).DoRaw(ctx)
				report("logs of "+p.Name, err)
				t.Logf("%s logs:\n%s", p.Name, b)
			}
		}
	})
}

// resetTeamNS deletes the team namespace (and with it every System and
// Environment, whose finalizers the manager runs) and waits until it is gone.
func resetTeamNS(ctx context.Context) error {
	err := c.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: teamNS}})
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	return wait.PollUntilContextTimeout(ctx, time.Second, 4*time.Minute, true, func(ctx context.Context) (bool, error) {
		err := c.Get(ctx, types.NamespacedName{Name: teamNS}, &corev1.Namespace{})
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	})
}

func cond(env *v1.Environment, typ string) *metav1.Condition {
	return meta.FindStatusCondition(env.Status.Conditions, typ)
}

// newEnv creates an Environment from examples/<dir>/environment.yaml under name.
func newEnv(t *testing.T, dir, name string) *v1.Environment {
	t.Helper()
	env := &v1.Environment{}
	load(t, dir+"/environment.yaml", env)
	env.Name, env.Namespace = name, teamNS
	if err := c.Create(t.Context(), env); err != nil {
		t.Fatal(err)
	}
	return env
}

// waitEnv polls until the Environment satisfies ok and returns it.
func waitEnv(t *testing.T, name string, timeout time.Duration, what string, ok func(*v1.Environment) bool) *v1.Environment {
	t.Helper()
	var env v1.Environment
	eventually(t, timeout, what, func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, types.NamespacedName{Namespace: teamNS, Name: name}, &env); err != nil {
			return false, err
		}
		return ok(&env), nil
	})
	return &env
}

func ready(e *v1.Environment) bool {
	r := cond(e, "Ready")
	return r != nil && r.Status == metav1.ConditionTrue && r.ObservedGeneration == e.Generation
}

func TestE2E(t *testing.T) {
	ctx := t.Context()
	dumpOnFailure(t)

	// Start from nothing so a previous (failed) run cannot interfere; on
	// success leave nothing behind. A failed run keeps its objects for debugging.
	if err := resetTeamNS(ctx); err != nil {
		t.Fatalf("reset %s: %v", teamNS, err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			return
		}
		if err := resetTeamNS(context.Background()); err != nil {
			t.Errorf("cleanup %s: %v", teamNS, err)
		}
	})
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: teamNS}}); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"shop", "bad"} {
		sys := &v1.System{}
		load(t, d+"/system.yaml", sys)
		sys.Namespace = teamNS
		if err := c.Create(ctx, sys); err != nil {
			t.Fatal(err)
		}
	}

	// The three subtests below share the two shop environments, so they run in order.
	var nsA, nsB string
	t.Run("ShopReady", func(t *testing.T) {
		newEnv(t, "shop", "shop-a")
		newEnv(t, "shop", "shop-b")
		a := waitEnv(t, "shop-a", 3*time.Minute, "shop-a Ready", ready)
		b := waitEnv(t, "shop-b", 3*time.Minute, "shop-b Ready", ready)
		nsA, nsB = a.Status.Namespace, b.Status.Namespace
		if nsA == "" || nsA == nsB {
			t.Fatalf("namespaces %q and %q must be set and distinct", nsA, nsB)
		}

		var deps appsv1.DeploymentList
		if err := c.List(ctx, &deps, client.InNamespace(nsA)); err != nil {
			t.Fatal(err)
		}
		if len(deps.Items) != 3 {
			t.Fatalf("got %d Deployments in %s, want 3", len(deps.Items), nsA)
		}
		for _, d := range deps.Items {
			avail := false
			for _, dc := range d.Status.Conditions {
				avail = avail || (dc.Type == appsv1.DeploymentAvailable && dc.Status == corev1.ConditionTrue)
			}
			if !avail {
				t.Errorf("Deployment %s is not Available", d.Name)
			}
		}

		var ns corev1.Namespace
		if err := c.Get(ctx, types.NamespacedName{Name: nsA}, &ns); err != nil {
			t.Fatal(err)
		}
		if got := ns.Labels["pod-security.kubernetes.io/enforce"]; got != "restricted" {
			t.Errorf("PSA enforce label = %q, want restricted", got)
		}
		var np networkingv1.NetworkPolicy
		if err := c.Get(ctx, types.NamespacedName{Namespace: nsA, Name: "default-deny"}, &np); err != nil {
			t.Errorf("default-deny NetworkPolicy: %v", err)
		}
		var rq corev1.ResourceQuotaList
		if err := c.List(ctx, &rq, client.InNamespace(nsA)); err != nil || len(rq.Items) == 0 {
			t.Errorf("ResourceQuota: %d items, err %v", len(rq.Items), err)
		}
	})

	t.Run("GuardrailRepair", func(t *testing.T) {
		if nsA == "" {
			t.Skip("ShopReady did not complete")
		}
		key := types.NamespacedName{Namespace: nsA, Name: "default-deny"}
		var np networkingv1.NetworkPolicy
		if err := c.Get(ctx, key, &np); err != nil {
			t.Fatal(err)
		}
		if err := c.Delete(ctx, &np); err != nil {
			t.Fatal(err)
		}
		// Only the guardrail watch is this fast; the resync is minutes away.
		eventually(t, 20*time.Second, "default-deny restored", func(ctx context.Context) (bool, error) {
			var got networkingv1.NetworkPolicy
			err := c.Get(ctx, key, &got)
			return err == nil && got.UID != np.UID, client.IgnoreNotFound(err)
		})
	})

	t.Run("NetworkIsolation", func(t *testing.T) {
		if nsA == "" {
			t.Skip("ShopReady did not complete")
		}
		var svcB corev1.Service
		if err := c.Get(ctx, types.NamespacedName{Namespace: nsB, Name: "frontend"}, &svcB); err != nil {
			t.Fatal(err)
		}
		// ClusterIP, not DNS, so a failure is the NetworkPolicy and not name resolution.
		var svcA corev1.Service
		if err := c.Get(ctx, types.NamespacedName{Namespace: nsA, Name: "frontend"}, &svcA); err != nil {
			t.Fatal(err)
		}
		cases := []struct {
			name, ns, target string
			wantOK           bool
		}{
			{"a-to-own-frontend-by-dns", nsA, "frontend:80", true},
			{"a-to-own-frontend-by-ip", nsA, svcA.Spec.ClusterIP + ":80", true},
			{"b-to-own-frontend", nsB, svcB.Spec.ClusterIP + ":80", true},
			{"a-to-b-frontend", nsA, svcB.Spec.ClusterIP + ":80", false},
			{"b-to-a-frontend", nsB, svcA.Spec.ClusterIP + ":80", false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var ok bool
				var out string
				if tc.wantOK {
					// Right after the Deployments are Available CoreDNS and the endpoints may still be warming up.
					attempt := 0
					eventually(t, time.Minute, "connect "+tc.target+" from "+tc.ns, func(context.Context) (bool, error) {
						attempt++
						ok, out = runConnect(t, tc.ns, fmt.Sprintf("%s-%d", tc.name, attempt), tc.target)
						return ok, nil
					})
				} else {
					ok, out = runConnect(t, tc.ns, tc.name, tc.target)
				}
				switch {
				case ok != tc.wantOK:
					t.Fatalf("connect %s from %s: reachable=%t (%q), want %t", tc.target, tc.ns, ok, out, tc.wantOK)
				case !ok && out != "TIMEOUT":
					// A refusal, crash or bad argument is not isolation.
					t.Fatalf("connect %s from %s failed, but not with a timeout: %q", tc.target, tc.ns, out)
				}
			})
		}
	})

	// ref: main is resolved through the fake GitHub's /commits endpoint;
	// imageDigest stays explicit because the fake registry story is unit-tested.
	// Previews are on in e2e (hack/e2e-setup.sh): shop's frontend chart ships an
	// Ingress on the environment's preview host, only pods labelled like the
	// ingress controller in its namespace reach the environment, and no
	// identity may claim a foreign host.
	t.Run("PreviewIngress", func(t *testing.T) {
		if nsA == "" {
			t.Skip("ShopReady did not complete")
		}
		want := apply.PreviewLabel(nsA) + ".preview.e2e.test"
		env := waitEnv(t, "shop-a", time.Minute, "shop-a status.host", func(e *v1.Environment) bool { return e.Status.Host != "" })
		if env.Status.Host != want {
			t.Fatalf("status.host = %q, want %q", env.Status.Host, want)
		}
		var ing networkingv1.Ingress
		if err := c.Get(ctx, types.NamespacedName{Namespace: nsA, Name: "frontend"}, &ing); err != nil {
			t.Fatal(err)
		}
		if h := ing.Spec.Rules[0].Host; h != want || ptr.Deref(ing.Spec.IngressClassName, "") != "e2e" {
			t.Fatalf("Ingress host/class = %q/%v, want %q/e2e", h, ing.Spec.IngressClassName, want)
		}

		var svc corev1.Service
		if err := c.Get(ctx, types.NamespacedName{Namespace: nsA, Name: "frontend"}, &svc); err != nil {
			t.Fatal(err)
		}
		target := svc.Spec.ClusterIP + ":80"
		attempt := 0
		eventually(t, time.Minute, "the ingress controller to reach "+nsA, func(context.Context) (bool, error) {
			attempt++
			ok, _ := runConnectAs(t, "ingress-e2e", fmt.Sprintf("controller-%d", attempt), target, map[string]string{"app": "fake-ingress"})
			return ok, nil
		})
		if ok, out := runConnect(t, "ingress-e2e", "not-controller", target); ok || out != "TIMEOUT" {
			t.Fatalf("unlabelled pod in the controller namespace: reachable=%t (%q), want TIMEOUT", ok, out)
		}

		// The admission policy holds for every identity, cluster-admin included.
		steal := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: "steal", Namespace: nsA}, Spec: *ing.Spec.DeepCopy()}
		steal.Spec.Rules[0].Host = "login.example.com"
		if err := c.Create(ctx, steal, client.DryRunAll); err == nil || !strings.Contains(err.Error(), "stackyard-preview-ingress") {
			t.Fatalf("foreign-host Ingress as admin: err = %v, want a stackyard-preview-ingress denial", err)
		}
		// preview.subdomains is on in e2e: one DNS label in front of the host is
		// admitted (an Ingress a workload creates per game server), two are not.
		gs := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: "gs", Namespace: nsA}, Spec: *ing.Spec.DeepCopy()}
		gs.Spec.Rules[0].Host = "gs-1." + want
		gs.Spec.TLS = nil
		if err := c.Create(ctx, gs, client.DryRunAll); err != nil {
			t.Fatalf("one-label subdomain Ingress: %v, want admitted", err)
		}
		gs.Spec.Rules[0].Host = "a.gs-1." + want
		if err := c.Create(ctx, gs, client.DryRunAll); err == nil || !strings.Contains(err.Error(), "stackyard-preview-ingress") {
			t.Fatalf("two-label subdomain Ingress: err = %v, want a stackyard-preview-ingress denial", err)
		}

		// preview.prefixes is on too: <p>-<label>.<domain> is admitted, a dotted prefix is not.
		gs.Spec.Rules[0].Host = "gs-1-" + want
		if err := c.Create(ctx, gs, client.DryRunAll); err != nil {
			t.Fatalf("prefixed-host Ingress: %v, want admitted", err)
		}
		gs.Spec.Rules[0].Host = "a.b-" + want
		if err := c.Create(ctx, gs, client.DryRunAll); err == nil || !strings.Contains(err.Error(), "stackyard-preview-ingress") {
			t.Fatalf("dotted-prefix Ingress: err = %v, want a stackyard-preview-ingress denial", err)
		}

		// And a chart claiming a foreign host is refused before anything is applied.
		sys := &v1.System{}
		load(t, "bad/system.yaml", sys)
		sys.Name, sys.Namespace = "bad-ingress", teamNS
		sys.Spec.Components[0].ChartPath = "charts/bad-ingress"
		if err := c.Create(ctx, sys); err != nil {
			t.Fatal(err)
		}
		bad := &v1.Environment{}
		load(t, "bad/environment.yaml", bad)
		bad.Name, bad.Namespace, bad.Spec.SystemName = "bad-ingress", teamNS, "bad-ingress"
		if err := c.Create(ctx, bad); err != nil {
			t.Fatal(err)
		}
		got := waitEnv(t, "bad-ingress", 2*time.Minute, "bad-ingress Deployed=False", func(e *v1.Environment) bool {
			d := cond(e, "Deployed")
			return d != nil && d.Status == metav1.ConditionFalse
		})
		if d := cond(got, "Deployed"); d.Reason != "RenderRejected" || !strings.Contains(d.Message, "preview host") {
			t.Errorf("Deployed = %s/%q, want RenderRejected naming the preview host", d.Reason, d.Message)
		}
	})

	t.Run("RefResolvesToCommit", func(t *testing.T) {
		env := &v1.Environment{}
		load(t, "shop/environment.yaml", env)
		env.Name, env.Namespace = "shop-ref", teamNS
		for name, o := range env.Spec.Components {
			env.Spec.Components[name] = v1.ComponentOverride{Ref: "main", ImageDigest: o.ImageDigest}
		}
		if err := c.Create(ctx, env); err != nil {
			t.Fatal(err)
		}
		got := waitEnv(t, "shop-ref", 3*time.Minute, "shop-ref Ready", ready)
		var rev v1.EnvironmentRevision
		if err := c.Get(ctx, types.NamespacedName{Namespace: teamNS, Name: got.Status.DesiredRevision}, &rev); err != nil {
			t.Fatal(err)
		}
		sum := sha1.Sum([]byte("stackyard-examples/shop@main")) // fakegithub's SHA for the ref
		want := hex.EncodeToString(sum[:])
		if len(rev.Spec.Components) != 3 {
			t.Fatalf("revision has %d components, want 3", len(rev.Spec.Components))
		}
		for _, comp := range rev.Spec.Components {
			if comp.ChartSource.Commit != want {
				t.Errorf("%s commit = %s, want %s (never the ref)", comp.Name, comp.ChartSource.Commit, want)
			}
		}
	})

	// Real GitHub answers an unknown ref with 422; that must be RefNotFound
	// (retried every refRetry), not an error retried with backoff.
	t.Run("UnknownRefIsRefNotFound", func(t *testing.T) {
		env := &v1.Environment{}
		load(t, "shop/environment.yaml", env)
		env.Name, env.Namespace = "shop-badref", teamNS
		for name, o := range env.Spec.Components {
			env.Spec.Components[name] = v1.ComponentOverride{Ref: "does-not-exist-xyz", ImageDigest: o.ImageDigest}
		}
		if err := c.Create(ctx, env); err != nil {
			t.Fatal(err)
		}
		waitEnv(t, "shop-badref", 2*time.Minute, "Resolved=False/RefNotFound", func(e *v1.Environment) bool {
			rc := cond(e, "Resolved")
			return rc != nil && rc.Status == metav1.ConditionFalse && rc.Reason == "RefNotFound"
		})
		time.Sleep(60 * time.Second) // backoff retries would pile up here
		b, err := cs.CoreV1().Services("stackyard-system").ProxyGet("http", "fakegithub", "80", "/_hits", nil).DoRaw(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var hits map[string]int
		if err := json.Unmarshal(b, &hits); err != nil {
			t.Fatal(err)
		}
		n := 0
		for path, h := range hits {
			if strings.HasSuffix(path, "/commits/does-not-exist-xyz") {
				n += h
			}
		}
		if n == 0 || n > 2 {
			t.Errorf("fakegithub saw %d commit calls for the unknown ref in ~60s (%v), want 1..2", n, hits)
		}
	})

	t.Run("DeleteRemovesNamespace", func(t *testing.T) {
		if nsA == "" {
			t.Skip("ShopReady did not complete")
		}
		for _, name := range []string{"shop-a", "shop-b"} {
			if err := c.Delete(ctx, &v1.Environment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: teamNS}}); err != nil {
				t.Fatal(err)
			}
		}
		for _, ns := range []string{nsA, nsB} {
			eventually(t, 3*time.Minute, "namespace "+ns+" removed", func(ctx context.Context) (bool, error) {
				err := c.Get(ctx, types.NamespacedName{Name: ns}, &corev1.Namespace{})
				return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
			})
		}
		for _, name := range []string{"shop-a", "shop-b"} {
			eventually(t, time.Minute, "Environment "+name+" gone", func(ctx context.Context) (bool, error) {
				err := c.Get(ctx, types.NamespacedName{Namespace: teamNS, Name: name}, &v1.Environment{})
				return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
			})
		}
	})

	t.Run("BadChartRejected", func(t *testing.T) {
		newEnv(t, "bad", "bad")
		env := waitEnv(t, "bad", 2*time.Minute, "bad Deployed=False", func(e *v1.Environment) bool {
			d := cond(e, "Deployed")
			return d != nil && d.Status == metav1.ConditionFalse
		})
		d := cond(env, "Deployed")
		if d.Reason != "RenderRejected" || !strings.Contains(d.Message, "ClusterRole") {
			t.Errorf("Deployed = %s/%q, want RenderRejected mentioning ClusterRole", d.Reason, d.Message)
		}
		var cr rbacv1.ClusterRole
		err := c.Get(ctx, types.NamespacedName{Name: "stackyard-e2e-bad"}, &cr)
		if !apierrors.IsNotFound(err) {
			t.Errorf("ClusterRole stackyard-e2e-bad: get error %v, want NotFound", err)
		}
	})

	t.Run("ChartPolicy", func(t *testing.T) {
		mkSystem := func(name, chart string) {
			sys := &v1.System{}
			load(t, "informer/system.yaml", sys)
			sys.Name, sys.Namespace = name, teamNS
			sys.Spec.Components[0].ChartPath = chart
			if err := c.Create(ctx, sys); err != nil {
				t.Fatal(err)
			}
		}
		mkEnv := func(name, system string) *v1.Environment {
			env := &v1.Environment{}
			load(t, "informer/environment.yaml", env)
			env.Name, env.Namespace, env.Spec.SystemName = name, teamNS, system
			if err := c.Create(ctx, env); err != nil {
				t.Fatal(err)
			}
			return env
		}
		deployedFalse := func(reason string) func(*v1.Environment) bool {
			return func(e *v1.Environment) bool {
				d := cond(e, "Deployed")
				return d != nil && d.Status == metav1.ConditionFalse && d.Reason == reason
			}
		}
		can := func(user, ns, verb, resource string) bool {
			sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: user,
				ResourceAttributes: &authorizationv1.ResourceAttributes{Verb: verb, Resource: resource, Namespace: ns}}}
			if err := c.Create(ctx, sar); err != nil {
				t.Fatal(err)
			}
			return sar.Status.Allowed
		}
		gone := func(what string, obj client.Object) {
			eventually(t, 2*time.Minute, what+" removed", func(ctx context.Context) (bool, error) {
				err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj)
				return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
			})
		}

		mkSystem("informer-nopolicy", "charts/informer")
		mkSystem("informer", "charts/informer")
		mkSystem("informer-secrets", "charts/informer-secrets")
		mkSystem("informer-namespaced", "charts/informer-namespaced")

		t.Run("NoPolicyRejected", func(t *testing.T) {
			mkEnv("informer-nopolicy", "informer-nopolicy")
			env := waitEnv(t, "informer-nopolicy", 2*time.Minute, "RenderRejected", deployedFalse("RenderRejected"))
			if m := cond(env, "Deployed").Message; !strings.Contains(m, "ServiceAccount not allowed for System") || !strings.Contains(m, "ask your platform admin to add it to a ChartPolicy") {
				t.Errorf("message = %q", m)
			}
		})

		// Cluster-scoped, so they outlive the team namespace: always remove them.
		ceiling, policy := &rbacv1.ClusterRole{}, &v1.ChartPolicy{}
		load(t, "informer/ceiling.yaml", ceiling)
		load(t, "informer/policy.yaml", policy)
		for _, o := range []client.Object{policy, ceiling} {
			if err := client.IgnoreNotFound(c.Delete(ctx, o.DeepCopyObject().(client.Object))); err != nil {
				t.Fatal(err)
			}
		}
		for _, o := range []client.Object{ceiling, policy} {
			if err := c.Create(ctx, o); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Delete(context.Background(), o) })
		}

		var clusterNS string
		t.Run("ClusterRBACReady", func(t *testing.T) {
			mkEnv("informer-a", "informer")
			env := waitEnv(t, "informer-a", 3*time.Minute, "informer-a Ready", ready)
			clusterNS = env.Status.Namespace
			user := "system:serviceaccount:" + clusterNS + ":informer"
			eventually(t, time.Minute, "the informer ServiceAccount to list pods cluster-wide", func(context.Context) (bool, error) {
				return can(user, "", "list", "pods"), nil
			})
			if can(user, "", "list", "secrets") {
				t.Error("the informer may list secrets, want only the ceiling (pods)")
			}
			var cr rbacv1.ClusterRole
			if err := c.Get(ctx, types.NamespacedName{Name: clusterNS + "-informer"}, &cr); err != nil {
				t.Errorf("ClusterRole: %v", err)
			}
			for _, name := range []string{clusterNS + "-informer", clusterNS + "-ceiling", clusterNS + "-rbac-writer"} {
				if err := c.Get(ctx, types.NamespacedName{Name: name}, &rbacv1.ClusterRoleBinding{}); err != nil {
					t.Errorf("ClusterRoleBinding %s: %v", name, err)
				}
			}
		})

		t.Run("ExceedingTheCeilingIsForbidden", func(t *testing.T) {
			env := mkEnv("informer-secrets", "informer-secrets")
			got := waitEnv(t, env.Name, 3*time.Minute, "ApplyForbidden", deployedFalse("ApplyForbidden"))
			if m := cond(got, "Deployed").Message; !strings.Contains(m, "secrets") {
				t.Errorf("message = %q, want the refused permission named", m)
			}
			err := c.Get(ctx, types.NamespacedName{Name: apply.NamespaceName(got.UID, got.Name) + "-informer"}, &rbacv1.ClusterRole{})
			if !apierrors.IsNotFound(err) {
				t.Errorf("the over-ceiling ClusterRole exists: %v", err)
			}
		})

		t.Run("NamespacedRBACReady", func(t *testing.T) {
			mkEnv("informer-ns", "informer-namespaced")
			env := waitEnv(t, "informer-ns", 3*time.Minute, "informer-ns Ready", ready)
			user := "system:serviceaccount:" + env.Status.Namespace + ":informer"
			eventually(t, time.Minute, "the informer ServiceAccount to list pods in its namespace", func(context.Context) (bool, error) {
				return can(user, env.Status.Namespace, "list", "pods"), nil
			})
			if can(user, "", "list", "pods") || can(user, clusterNS, "list", "pods") {
				t.Error("a namespaced grant must not reach pods cluster-wide or in another namespace")
			}
		})

		t.Run("DeleteRemovesClusterObjects", func(t *testing.T) {
			if clusterNS == "" {
				t.Skip("ClusterRBACReady did not complete")
			}
			if err := c.Delete(ctx, &v1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "informer-a", Namespace: teamNS}}); err != nil {
				t.Fatal(err)
			}
			gone("Environment informer-a", &v1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "informer-a", Namespace: teamNS}})
			gone("ClusterRole", &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: clusterNS + "-informer"}})
			for _, name := range []string{clusterNS + "-informer", clusterNS + "-ceiling", clusterNS + "-rbac-writer"} {
				gone("ClusterRoleBinding "+name, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}})
			}
		})
	})

	// The ExternalSecret and IngressRoute presets in examples/chartpolicy,
	// against real ExternalSecret and Traefik CRDs (hack/e2e-setup.sh) and a
	// fake-provider ClusterSecretStore: one chart each that passes a preset's
	// rules and one that breaks them. agones-fleet.yaml has render tests only.
	t.Run("CustomKinds", func(t *testing.T) {
		// Rejected by the rule itself: a rule that errors reports its message
		// too, inside "could not be evaluated".
		rejectedBy := func(msg string) func(e *v1.Environment) bool {
			return func(e *v1.Environment) bool {
				d := cond(e, "Deployed")
				return d != nil && d.Status == metav1.ConditionFalse && d.Reason == "RenderRejected" &&
					strings.Contains(d.Message, msg) && !strings.Contains(d.Message, "could not be evaluated")
			}
		}
		mk := func(chart string) {
			sys, env := &v1.System{}, &v1.Environment{}
			load(t, "custom-kinds/system.yaml", sys)
			load(t, "custom-kinds/environment.yaml", env)
			sys.Name, sys.Namespace = chart, teamNS
			sys.Spec.Components[0].ChartPath = "charts/" + chart
			env.Name, env.Namespace, env.Spec.SystemName = "ck-"+chart, teamNS, chart
			for _, o := range []client.Object{sys, env} {
				if err := c.Create(ctx, o); err != nil {
					t.Fatal(err)
				}
			}
		}
		// Cluster-scoped, so they outlive the team namespace: always remove them.
		// Ceilings are never merged, so each preset selects only its own Systems.
		loadPreset := func(file string, systems ...string) *v1.ChartPolicy {
			b, err := os.ReadFile(filepath.Join("..", "..", "examples", "chartpolicy", file))
			if err != nil {
				t.Fatal(err)
			}
			docs := strings.Split(string(b), "\n---\n")
			if len(docs) != 2 {
				t.Fatalf("%s: %d YAML documents, want the ceiling and the policy", file, len(docs))
			}
			ceiling, policy := &rbacv1.ClusterRole{}, &v1.ChartPolicy{}
			if err := yaml.UnmarshalStrict([]byte(docs[0]), ceiling); err != nil {
				t.Fatal(err)
			}
			if err := yaml.UnmarshalStrict([]byte(docs[1]), policy); err != nil {
				t.Fatal(err)
			}
			policy.Spec.Selector.Namespaces, policy.Spec.Selector.Systems = []string{teamNS}, systems
			for _, o := range []client.Object{ceiling, policy} {
				if err := client.IgnoreNotFound(c.Delete(ctx, o.DeepCopyObject().(client.Object))); err != nil {
					t.Fatal(err)
				}
				if err := c.Create(ctx, o); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := client.IgnoreNotFound(c.Delete(context.Background(), o)); err != nil {
						t.Errorf("delete %s: %v", o.GetName(), err)
					}
				})
			}
			return policy
		}
		loadPreset("external-secret.yaml", "secret-ok", "secret-foreign")
		routePolicy := loadPreset("traefik-ingressroute.yaml", "route-ok", "route-foreign")
		ir := func(ns string) *unstructured.Unstructured {
			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "IngressRoute"})
			u.SetNamespace(ns)
			u.SetName("app")
			return u
		}

		for _, chart := range []string{"secret-ok", "secret-foreign", "route-ok", "route-foreign"} {
			mk(chart)
		}

		t.Run("ExternalSecretWithinPrefixSyncs", func(t *testing.T) {
			env := waitEnv(t, "ck-secret-ok", 3*time.Minute, "ck-secret-ok Ready", ready)
			eventually(t, time.Minute, "the synced Secret db", func(ctx context.Context) (bool, error) {
				var s corev1.Secret
				err := c.Get(ctx, types.NamespacedName{Namespace: env.Status.Namespace, Name: "db"}, &s)
				_, ok := s.Data["password"]
				return err == nil && ok, client.IgnoreNotFound(err)
			})
		})

		t.Run("ExternalSecretOutsidePrefixRejected", func(t *testing.T) {
			waitEnv(t, "ck-secret-foreign", 2*time.Minute, "RenderRejected by the key prefix rule", rejectedBy("must start with pr-envs/<system>/"))
		})

		var routeNS string
		t.Run("IngressRouteOnPreviewHostApplies", func(t *testing.T) {
			env := waitEnv(t, "ck-route-ok", 3*time.Minute, "ck-route-ok Ready", ready)
			routeNS = env.Status.Namespace
			if err := c.Get(ctx, client.ObjectKeyFromObject(ir(routeNS)), ir(routeNS)); err != nil {
				t.Errorf("IngressRoute: %v", err)
			}
		})

		t.Run("IngressRouteForeignHostRejected", func(t *testing.T) {
			waitEnv(t, "ck-route-foreign", 2*time.Minute, "RenderRejected by the route match rule", rejectedBy("every route must match exactly Host("))
		})

		t.Run("DroppingTheKindDeletesTheObject", func(t *testing.T) {
			if routeNS == "" {
				t.Skip("IngressRouteOnPreviewHostApplies did not complete")
			}
			if err := c.Delete(ctx, routePolicy); err != nil {
				t.Fatal(err)
			}
			eventually(t, 2*time.Minute, "the IngressRoute removed", func(ctx context.Context) (bool, error) {
				err := c.Get(ctx, client.ObjectKeyFromObject(ir(routeNS)), ir(routeNS))
				return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
			})
			// Pruned by the controller, not gone with the whole namespace.
			var ns corev1.Namespace
			if err := c.Get(ctx, types.NamespacedName{Name: routeNS}, &ns); err != nil || ns.DeletionTimestamp != nil {
				t.Errorf("namespace %s: err = %v, deleting = %v", routeNS, err, ns.DeletionTimestamp != nil)
			}
		})
	})

	t.Run("ManagerRBAC", func(t *testing.T) {
		// bind is granted on every ClusterRole (ceilings cannot be named in
		// advance); the admission policy is what keeps it from cluster-admin,
		// and a SubjectAccessReview cannot see it. So make real (dry-run)
		// creates as the manager.
		cfg := rest.CopyConfig(restCfg)
		cfg.Impersonate = rest.ImpersonationConfig{UserName: mgrSA}
		mc, err := client.New(cfg, client.Options{Scheme: c.Scheme()})
		if err != nil {
			t.Fatal(err)
		}
		crb := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "sy-e2e-ceiling", Labels: map[string]string{"stackyard.dev/environment-uid": "e2e"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "cluster-admin"},
			Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "stackyard-apply", Namespace: "sy-e2e"}},
		}
		if err := mc.Create(ctx, crb, client.DryRunAll); err == nil || !strings.Contains(err.Error(), "may only bind") {
			t.Errorf("manager dry-run bind of cluster-admin: err = %v, want denied by the stackyard-manager-rbac policy", err)
		}
		crb.RoleRef.Name = "stackyard-ceiling-informer"
		crb.Subjects = []rbacv1.Subject{{Kind: "User", Name: "mallory"}}
		if err := mc.Create(ctx, crb, client.DryRunAll); err == nil || !strings.Contains(err.Error(), "may only bind") {
			t.Errorf("manager dry-run bind of a ceiling to an arbitrary subject: err = %v, want denied", err)
		}
		crb.Subjects = []rbacv1.Subject{{Kind: "ServiceAccount", Name: "stackyard-apply", Namespace: "sy-e2e"}}
		if err := mc.Create(ctx, crb, client.DryRunAll); err != nil {
			t.Errorf("manager dry-run bind of a ceiling to the apply SA: %v", err)
		}
		rb := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "e2e-should-be-denied", Namespace: "kube-system"},
			RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "stackyard-env-apply"},
			Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "stackyard-apply", Namespace: "kube-system"}},
		}
		err = mc.Create(ctx, rb, client.DryRunAll)
		if !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err) {
			t.Errorf("manager dry-run create of rolebinding in kube-system: err = %v, want denied", err)
		} else if !strings.Contains(err.Error(), "sy-") {
			t.Errorf("denied, but not by the stackyard-manager-scope policy: %v", err)
		}
	})

	// Crash the leader mid-deploy (grace 0: the Lease is not released): the
	// standby must take the Lease and finish the Environment.
	t.Run("LeaderFailover", func(t *testing.T) {
		const mgrNS = "stackyard-system"
		leader := func(ctx context.Context) (string, error) {
			var l coordinationv1.Lease
			err := c.Get(ctx, types.NamespacedName{Namespace: mgrNS, Name: "stackyard.stackyard.dev"}, &l)
			pod, _, _ := strings.Cut(ptr.Deref(l.Spec.HolderIdentity, ""), "_") // <pod>_<uuid>
			return pod, err
		}
		old, err := leader(ctx)
		if err != nil || old == "" {
			t.Fatalf("leader = %q, err = %v", old, err)
		}
		newEnv(t, "shop", "shop-ha")
		waitEnv(t, "shop-ha", time.Minute, "shop-ha Resolved", func(e *v1.Environment) bool {
			r := cond(e, "Resolved")
			return r != nil && r.Status == metav1.ConditionTrue
		})
		if err := c.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: mgrNS, Name: old}}, client.GracePeriodSeconds(0)); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		eventually(t, time.Minute, "a new leader", func(ctx context.Context) (bool, error) {
			p, err := leader(ctx)
			return p != "" && p != old, err
		})
		t.Logf("leadership moved from %s after %s", old, time.Since(start).Round(time.Second))
		waitEnv(t, "shop-ha", 3*time.Minute, "shop-ha Ready after failover", ready)
		// shop-ha may have been Ready before the kill; an Environment created
		// now can only be deployed by the new leader.
		newEnv(t, "shop", "shop-ha2")
		waitEnv(t, "shop-ha2", 3*time.Minute, "shop-ha2 Ready under the new leader", ready)
		eventually(t, 2*time.Minute, "both manager replicas Ready again", func(ctx context.Context) (bool, error) {
			var d appsv1.Deployment
			err := c.Get(ctx, types.NamespacedName{Namespace: mgrNS, Name: "stackyard-manager"}, &d)
			return d.Status.ReadyReplicas == 2 && d.Status.UpdatedReplicas == 2, err
		})
	})
}

// runConnect runs agnhost connect from a pod in ns (made with admin
// credentials, restricted-PSA compliant) and reports whether the TCP
// connection succeeded, with the probe's output (agnhost prints TIMEOUT when
// the connection attempt times out).
func runConnect(t *testing.T, ns, name, target string) (ok bool, output string) {
	t.Helper()
	return runConnectAs(t, ns, name, target, nil)
}

// runConnectAs is runConnect from a pod carrying labels. The pod is deleted
// when the test ends (namespaces outside the environments outlive a run).
func runConnectAs(t *testing.T, ns, name, target string, labels map[string]string) (ok bool, output string) {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "probe-" + name, Namespace: ns, Labels: labels},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: ptr.To(false),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   ptr.To(true),
				RunAsUser:      ptr.To[int64](1000),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name:  "connect",
				Image: agnhostImg,
				Args:  []string{"connect", "--timeout=5s", target},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					ReadOnlyRootFilesystem:   ptr.To(true),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
					Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")},
				},
			}},
		},
	}
	if err := c.Create(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), pod) })
	var phase corev1.PodPhase
	eventually(t, 2*time.Minute, "probe pod "+name+" to finish", func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
			return false, err
		}
		phase = pod.Status.Phase
		return phase == corev1.PodSucceeded || phase == corev1.PodFailed, nil
	})
	logs, err := cs.CoreV1().Pods(ns).GetLogs(pod.Name, &corev1.PodLogOptions{}).DoRaw(t.Context())
	if err != nil {
		t.Fatalf("probe logs: %v", err)
	}
	return phase == corev1.PodSucceeded, strings.TrimSpace(string(logs))
}
