package apply

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

var (
	k8s      client.Client
	testRest *rest.Config
	scheme   *runtime.Scheme
)

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		return m.Run() // envtest tests skip visibly via needEnv
	}
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start envtest:", err)
		return 1
	}
	defer func() { _ = env.Stop() }()
	testRest = cfg

	scheme = runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		fmt.Fprintln(os.Stderr, "scheme:", err)
		return 1
	}
	if err := rbacv1.AddToScheme(scheme); err != nil {
		fmt.Fprintln(os.Stderr, "scheme:", err)
		return 1
	}
	if err := networkingv1.AddToScheme(scheme); err != nil {
		fmt.Fprintln(os.Stderr, "scheme:", err)
		return 1
	}
	if k8s, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		fmt.Fprintln(os.Stderr, "client:", err)
		return 1
	}
	// The real ClusterRole, so impersonated applies are authorised as in a cluster.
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
	// The ChartPolicy write roles, for the tests that use the apply identity's grants.
	b, err = os.ReadFile(filepath.Join("..", "..", "config", "rbac", "env-rbac-clusterroles.yaml"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "env-rbac ClusterRoles:", err)
		return 1
	}
	for _, doc := range strings.Split(string(b), "\n---\n") {
		var r rbacv1.ClusterRole
		err := yaml.UnmarshalStrict([]byte(doc), &r)
		if err == nil {
			err = k8s.Create(context.Background(), &r)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "env-rbac ClusterRole:", err)
			return 1
		}
	}
	return m.Run()
}

func needEnv(t *testing.T) {
	t.Helper()
	if k8s == nil {
		t.Skip("KUBEBUILDER_ASSETS is unset: run via `task test`")
	}
}

func newApplier() *Applier {
	return &Applier{Client: k8s, Reader: k8s, Config: testRest, Scheme: scheme}
}

var uidSeq int

// testEnv is an Environment identity (only UID, name and namespace are used).
func testEnv() *v1.Environment {
	uidSeq++
	return &v1.Environment{ObjectMeta: metav1.ObjectMeta{
		Name: "alice", Namespace: "team", UID: types.UID(fmt.Sprintf("apply-uid-%d-%d", os.Getpid(), uidSeq)),
	}}
}

func configMap(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": name, "namespace": ns},
		"data":     map[string]any{"k": "v"},
	}}
}

// retryRBAC retries f while the new namespace's RoleBinding has not reached
// the API server's authorizer (the same Forbidden the controller retries on).
func retryRBAC(t *testing.T, f func() error) error {
	t.Helper()
	var err error
	for range 100 {
		if err = f(); !apierrors.IsForbidden(err) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return err
}

func exists(t *testing.T, key types.NamespacedName, obj client.Object) bool {
	t.Helper()
	err := k8s.Get(t.Context(), key, obj)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

func TestApplyPrunesAndLabels(t *testing.T) {
	needEnv(t)
	a, env := newApplier(), testEnv()
	ns, err := a.EnsureNamespace(t.Context(), env, nil, "")
	if err != nil {
		t.Fatal(err)
	}

	var inv []v1.InventoryRef
	err = retryRBAC(t, func() error {
		var err error
		inv, err = a.Apply(t.Context(), env, ns, []*unstructured.Unstructured{configMap(ns, "a"), configMap(ns, "b")}, nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(inv) != 2 {
		t.Fatalf("inventory = %+v, want both ConfigMaps", inv)
	}
	var cm corev1.ConfigMap
	if !exists(t, types.NamespacedName{Namespace: ns, Name: "a"}, &cm) || cm.Labels[LabelEnvUID] != string(env.UID) || cm.Data["k"] != "v" {
		t.Fatalf("ConfigMap a = %+v, want it applied with the environment label", cm)
	}

	// b is no longer rendered: it is pruned, a stays.
	inv, err = a.Apply(t.Context(), env, ns, []*unstructured.Unstructured{configMap(ns, "a")}, inv)
	if err != nil {
		t.Fatal(err)
	}
	if len(inv) != 1 || inv[0].Name != "a" {
		t.Errorf("inventory = %+v, want only a", inv)
	}
	if exists(t, types.NamespacedName{Namespace: ns, Name: "b"}, &corev1.ConfigMap{}) {
		t.Error("ConfigMap b was not pruned")
	}
	if !exists(t, types.NamespacedName{Namespace: ns, Name: "a"}, &corev1.ConfigMap{}) {
		t.Error("ConfigMap a must stay")
	}

	// An object in another namespace is refused before anything is sent.
	if _, err := a.Apply(t.Context(), env, ns, []*unstructured.Unstructured{configMap("kube-system", "evil")}, inv); err == nil {
		t.Error("an object outside the environment namespace must be refused")
	}
}

func TestApplyBindings(t *testing.T) {
	needEnv(t)
	a, env := newApplier(), testEnv()
	ns, err := a.EnsureNamespace(t.Context(), env, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	data := map[string][]byte{"uri": []byte("postgres://x")}
	if err := retryRBAC(t, func() error {
		return a.ApplyBindings(t.Context(), env, ns, map[string]map[string][]byte{"postgres-binding": data})
	}); err != nil {
		t.Fatal(err)
	}
	var s corev1.Secret
	key := types.NamespacedName{Namespace: ns, Name: "postgres-binding"}
	if !exists(t, key, &s) || string(s.Data["uri"]) != "postgres://x" {
		t.Fatalf("binding Secret = %+v", s)
	}
	if s.Annotations[AnnotationSourceHash] != DataHash(data) || s.Labels[LabelEnvUID] != string(env.UID) {
		t.Errorf("binding metadata = %v %v", s.Annotations, s.Labels)
	}

	if err := a.DeleteBinding(t.Context(), env, ns, "postgres-binding"); err != nil {
		t.Fatal(err)
	}
	if exists(t, key, &corev1.Secret{}) {
		t.Error("binding Secret not deleted")
	}
	if err := a.DeleteBinding(t.Context(), env, ns, "postgres-binding"); err != nil {
		t.Errorf("deleting a missing binding must succeed: %v", err)
	}
}

func TestPruneSkipsForeignLabelled(t *testing.T) {
	needEnv(t)
	a, env := newApplier(), testEnv()
	ns, err := a.EnsureNamespace(t.Context(), env, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	// Not created by stackyard: no label. The inventory is untrusted input and names it.
	foreign := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "foreign", Namespace: ns}}
	other := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "other-env", Namespace: ns, Labels: map[string]string{LabelEnvUID: "someone-else"}}}
	for _, o := range []client.Object{foreign, other} {
		if err := k8s.Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
	prev := []v1.InventoryRef{{Version: "v1", Kind: "ConfigMap", Name: "foreign"}, {Version: "v1", Kind: "ConfigMap", Name: "other-env"}}
	err = retryRBAC(t, func() error {
		_, err := a.Apply(t.Context(), env, ns, nil, prev)
		return err
	})
	if err != nil {
		t.Fatalf("pruning objects that are not ours is a no-op, got %v", err)
	}
	for _, name := range []string{"foreign", "other-env"} {
		if !exists(t, types.NamespacedName{Namespace: ns, Name: name}, &corev1.ConfigMap{}) {
			t.Errorf("ConfigMap %s was deleted although it does not carry this environment's label", name)
		}
	}
}

func TestEnsureNamespaceRefusesForeignUID(t *testing.T) {
	needEnv(t)
	for name, labels := range map[string]map[string]string{
		"other uid":  {LabelEnvUID: "another-environment"},
		"no label":   nil,
		"wrong name": {"stackyard.dev/environment": "alice"},
	} {
		t.Run(name, func(t *testing.T) {
			env := testEnv()
			ns := NamespaceName(env.UID, env.Name)
			if err := k8s.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: labels}}); err != nil {
				t.Fatal(err)
			}
			if _, err := newApplier().EnsureNamespace(t.Context(), env, nil, ""); !errors.Is(err, ErrNamespaceConflict) {
				t.Fatalf("err = %v, want ErrNamespaceConflict", err)
			}
			var got corev1.Namespace
			if err := k8s.Get(t.Context(), types.NamespacedName{Name: ns}, &got); err != nil {
				t.Fatal(err)
			}
			if got.Labels[LabelEnvUID] == string(env.UID) {
				t.Error("a foreign namespace must not be relabelled")
			}
		})
	}
}

// Deleting a pruned Deployment in the foreground would leave its pods behind
// if the garbage collector is slow; prune asks for background propagation.
func TestPruneDeletesWithBackgroundPropagation(t *testing.T) {
	env := testEnv()
	labelled := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "gone", Namespace: "ns", Labels: map[string]string{LabelEnvUID: string(env.UID)}}}
	var got *metav1.DeletionPropagation
	c := fake.NewClientBuilder().WithScheme(scheme0(t)).WithObjects(labelled).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			var do client.DeleteOptions
			do.ApplyOptions(opts)
			got = do.PropagationPolicy
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()
	if err := prune(t.Context(), c, env, "ns", v1.InventoryRef{Version: "v1", Kind: "ConfigMap", Name: "gone"}); err != nil {
		t.Fatal(err)
	}
	if got == nil || *got != metav1.DeletePropagationBackground {
		t.Fatalf("propagation policy = %v, want Background", got)
	}
}

func scheme0(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

// Objects are applied in Helm's install order, not file order: a RoleBinding
// that sorts before its Role would otherwise always fail the escalation check.
func TestApplyOrdersObjectsByKind(t *testing.T) {
	needEnv(t)
	a, env := newApplier(), testEnv()
	ns, err := a.EnsureNamespace(t.Context(), env, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.EnsureGrants(t.Context(), env, ns, Grants{Roles: true}); err != nil {
		t.Fatal(err)
	}
	// Wait for the new namespace's RBAC to reach the authorizer, so the next call is not racing it.
	if err := retryRBAC(t, func() error {
		_, err := a.Apply(t.Context(), env, ns, []*unstructured.Unstructured{configMap(ns, "warmup")}, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rule := []any{map[string]any{"apiGroups": []any{""}, "resources": []any{"configmaps"}, "verbs": []any{"get"}}}
	binding := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": rbacGroup + "/v1", "kind": "RoleBinding",
		"metadata": map[string]any{"name": "a-binding", "namespace": ns},
		"roleRef":  map[string]any{"apiGroup": rbacGroup, "kind": "Role", "name": "b-role"},
		"subjects": []any{map[string]any{"kind": "ServiceAccount", "name": "default", "namespace": ns}},
	}}
	role := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": rbacGroup + "/v1", "kind": "Role",
		"metadata": map[string]any{"name": "b-role", "namespace": ns},
		"rules":    rule,
	}}
	objs := []*unstructured.Unstructured{binding, role, configMap(ns, "cm")}
	inv, err := a.Apply(t.Context(), env, ns, objs, nil)
	if err != nil {
		t.Fatalf("a RoleBinding listed before its Role must apply: %v", err)
	}
	if len(inv) != 3 {
		t.Errorf("inventory = %+v, want all three objects", inv)
	}
	if objs[0].GetKind() != "RoleBinding" {
		t.Error("Apply must not reorder the caller's slice")
	}
}
