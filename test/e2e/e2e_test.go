//go:build e2e

// Package e2e runs against the kind cluster made by hack/e2e-setup.sh.
package e2e

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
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

	v1 "github.com/Jacobbrewer1/stackyard/api/v1alpha1"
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
	b, err := os.ReadFile(filepath.Join("../../examples", file))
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

// dumpOnFailure prints manager logs and every Environment's status if t fails.
func dumpOnFailure(t *testing.T) {
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		ctx := context.Background()
		var envs v1.EnvironmentList
		if err := c.List(ctx, &envs, client.InNamespace(teamNS)); err == nil {
			for _, e := range envs.Items {
				b, _ := yaml.Marshal(e.Status)
				t.Logf("Environment %s status:\n%s", e.Name, b)
			}
		}
		pods, _ := cs.CoreV1().Pods("stackyard-system").List(ctx, metav1.ListOptions{LabelSelector: "app=stackyard-manager"})
		for _, p := range pods.Items {
			rc, err := cs.CoreV1().Pods(p.Namespace).GetLogs(p.Name, &corev1.PodLogOptions{TailLines: ptr.To[int64](200)}).Stream(ctx)
			if err != nil {
				t.Logf("manager logs: %v", err)
				continue
			}
			b, _ := io.ReadAll(rc)
			_ = rc.Close()
			t.Logf("manager %s logs:\n%s", p.Name, b)
		}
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

	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: teamNS}}); client.IgnoreAlreadyExists(err) != nil {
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

	t.Run("NetworkIsolation", func(t *testing.T) {
		if nsA == "" {
			t.Skip("ShopReady did not complete")
		}
		var svcB corev1.Service
		if err := c.Get(ctx, types.NamespacedName{Namespace: nsB, Name: "frontend"}, &svcB); err != nil {
			t.Fatal(err)
		}
		// ClusterIP, not DNS, so a failure is the NetworkPolicy and not name resolution.
		cases := []struct {
			name, target string
			wantOK       bool
		}{
			{"own-frontend", "frontend:80", true},
			{"other-env-frontend", svcB.Spec.ClusterIP + ":80", false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := runConnect(t, nsA, tc.name, tc.target)
				if got != tc.wantOK {
					t.Fatalf("connect %s from %s: reachable=%t, want %t", tc.target, nsA, got, tc.wantOK)
				}
			})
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

	t.Run("ManagerRBAC", func(t *testing.T) {
		sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: mgrSA,
			ResourceAttributes: &authorizationv1.ResourceAttributes{Verb: "bind", Group: "rbac.authorization.k8s.io", Resource: "clusterroles", Name: "cluster-admin"}}}
		if err := c.Create(ctx, sar); err != nil {
			t.Fatal(err)
		}
		if sar.Status.Allowed {
			t.Error("manager may bind clusterrole cluster-admin, want denied")
		}

		// RBAC alone would allow rolebindings anywhere; the ValidatingAdmissionPolicy
		// is what stops kube-system, and a SubjectAccessReview cannot see it. So
		// make a real (dry-run) create as the manager.
		cfg := rest.CopyConfig(restCfg)
		cfg.Impersonate = rest.ImpersonationConfig{UserName: mgrSA}
		mc, err := client.New(cfg, client.Options{Scheme: c.Scheme()})
		if err != nil {
			t.Fatal(err)
		}
		rb := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "e2e-should-be-denied", Namespace: "kube-system"},
			RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "stackyard-env-apply"},
			Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "default", Namespace: "kube-system"}},
		}
		err = mc.Create(ctx, rb, client.DryRunAll)
		if !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err) {
			t.Errorf("manager dry-run create of rolebinding in kube-system: err = %v, want denied", err)
		} else if !strings.Contains(err.Error(), "sy-") {
			t.Errorf("denied, but not by the stackyard-manager-scope policy: %v", err)
		}
	})
}

// runConnect runs agnhost connect from a pod in ns (made with admin
// credentials, restricted-PSA compliant) and reports whether the TCP
// connection succeeded.
func runConnect(t *testing.T, ns, name, target string) bool {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "probe-" + name, Namespace: ns},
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
	var phase corev1.PodPhase
	eventually(t, 2*time.Minute, "probe pod "+name+" to finish", func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
			return false, err
		}
		phase = pod.Status.Phase
		return phase == corev1.PodSucceeded || phase == corev1.PodFailed, nil
	})
	return phase == corev1.PodSucceeded
}
