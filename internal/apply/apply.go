package apply

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net/http"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/transport"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

// ImpersonatedClient returns a client acting as the environment's
// stackyard-apply ServiceAccount, cached per environment UID. All of them share
// one underlying HTTP transport; only the impersonation headers differ.
func (a *Applier) ImpersonatedClient(env *v1.Environment, ns string) (client.Client, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if e, ok := a.clients[env.UID]; ok {
		return e.c, nil
	}
	if a.base == nil {
		base, err := rest.HTTPClientFor(a.Config)
		if err != nil {
			return nil, fmt.Errorf("build http client: %w", err)
		}
		a.base = base
	}
	hc := &http.Client{
		Timeout: a.base.Timeout,
		Transport: transport.NewImpersonatingRoundTripper(transport.ImpersonationConfig{
			UserName: fmt.Sprintf("system:serviceaccount:%s:%s", ns, ApplyServiceAccount),
		}, a.base.Transport),
	}
	c, err := client.New(a.Config, client.Options{Scheme: a.Scheme, Mapper: a.Client.RESTMapper(), HTTPClient: hc})
	if err != nil {
		return nil, fmt.Errorf("build impersonating client: %w", err)
	}
	if a.clients == nil {
		a.clients = map[types.UID]cachedClient{}
	}
	a.clients[env.UID] = cachedClient{key: client.ObjectKeyFromObject(env), c: c}
	return c, nil
}

type cachedClient struct {
	key types.NamespacedName
	c   client.Client
}

// Forget drops the cached impersonating client of a deleted environment.
func (a *Applier) Forget(key types.NamespacedName) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for uid, e := range a.clients {
		if e.key == key {
			delete(a.clients, uid)
		}
	}
	for uid, e := range a.grants {
		if e.key == key {
			delete(a.grants, uid)
		}
	}
}

func refOf(o *unstructured.Unstructured) v1.InventoryRef {
	gvk := o.GroupVersionKind()
	return v1.InventoryRef{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind, Name: o.GetName()}
}

// Apply server-side applies objs into ns as the environment's apply
// ServiceAccount, then deletes objects in prev that are no longer rendered.
// It returns the new inventory; on error the inventory is prev plus whatever
// was applied, so a later prune still sees it.
func (a *Applier) Apply(ctx context.Context, env *v1.Environment, ns string, objs []*unstructured.Unstructured, prev []v1.InventoryRef) ([]v1.InventoryRef, error) {
	c, err := a.ImpersonatedClient(env, ns)
	if err != nil {
		return prev, err
	}
	objs = slices.Clone(objs)
	slices.SortStableFunc(objs, func(a, b *unstructured.Unstructured) int { return installRank(a.GetKind()) - installRank(b.GetKind()) })
	inv := make([]v1.InventoryRef, 0, len(objs))
	seen := map[v1.InventoryRef]bool{}
	for _, o := range objs {
		if want := ns; IsClusterScoped(o.GroupVersionKind().Group, o.GetKind()) {
			want = "" // cluster-scoped: render guarantees it has no namespace
			if o.GetNamespace() != want {
				return unionRefs(prev, inv), fmt.Errorf("%s %q is cluster-scoped but has namespace %q", o.GetKind(), o.GetName(), o.GetNamespace())
			}
		} else if o.GetNamespace() != ns {
			return unionRefs(prev, inv), fmt.Errorf("%s %q is in namespace %q, not %q", o.GetKind(), o.GetName(), o.GetNamespace(), ns)
		}
		if IsClusterScoped(o.GroupVersionKind().Group, o.GetKind()) {
			if err := a.checkClusterObject(ctx, env, o); err != nil {
				return unionRefs(prev, inv), &ObjectError{Kind: o.GetKind(), Group: o.GroupVersionKind().Group, Name: o.GetName(), Err: err}
			}
		}
		obj := o.DeepCopy()
		labels := obj.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		labels[LabelEnvUID] = string(env.UID) // selects this environment in label-scoped caches
		obj.SetLabels(labels)
		if err := a.apply(ctx, c, obj); err != nil {
			return unionRefs(prev, inv), &ObjectError{Kind: o.GetKind(), Group: o.GroupVersionKind().Group, Name: o.GetName(), Err: err}
		}
		r := refOf(o)
		seen[r] = true
		inv = append(inv, r)
	}
	var pruneErr error
	for _, r := range prev {
		if seen[r] {
			continue
		}
		// The manager deletes cluster-scoped objects (its delete rights are
		// confined to sy-* objects with the environment label), so pruning
		// still works after a policy stopped granting the writer role.
		pc, pns := c, ns
		if IsClusterScoped(r.Group, r.Kind) {
			pc, pns = a.Client, ""
		}
		if err := prune(ctx, pc, env, pns, r); err != nil {
			// Keep it in the inventory so the next reconcile retries.
			inv = append(inv, r)
			if pruneErr == nil {
				pruneErr = fmt.Errorf("prune %s %q: %w", r.Kind, r.Name, err)
			}
		}
	}
	return inv, pruneErr
}

// installOrder is Helm's install order restricted to the kinds a chart may
// render: a binding needs its role (RBAC escalation checks the referenced
// role), and workloads need the config, ServiceAccounts and Secrets they use.
var installOrder = []string{
	"PodDisruptionBudget", "ServiceAccount", "Secret", "ConfigMap", "PersistentVolumeClaim",
	"ClusterRole", "ClusterRoleBinding", "Role", "RoleBinding",
	"Service", "Deployment", "HorizontalPodAutoscaler", "StatefulSet", "Job", "CronJob",
}

// installRank orders kinds for Apply; unknown kinds go last (render refuses them anyway).
func installRank(kind string) int {
	if i := slices.Index(installOrder, kind); i >= 0 {
		return i
	}
	return len(installOrder)
}

// prune deletes r from ns if it still exists and carries this environment's
// label. An object that is gone, or a kind the cluster no longer serves, is success.
func prune(ctx context.Context, c client.Client, env *v1.Environment, ns string, r v1.InventoryRef) error {
	stale := &unstructured.Unstructured{}
	stale.SetGroupVersionKind(schema.GroupVersionKind{Group: r.Group, Version: r.Version, Kind: r.Kind})
	err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: r.Name}, stale)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if stale.GetLabels()[LabelEnvUID] != string(env.UID) {
		return nil // not ours: the inventory is untrusted input
	}
	uid := stale.GetUID()
	// Background: dependents (a Deployment's ReplicaSets and Pods) go too.
	err = c.Delete(ctx, stale, client.Preconditions{UID: &uid}, client.PropagationPolicy(metav1.DeletePropagationBackground))
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	return err
}

func unionRefs(a, b []v1.InventoryRef) []v1.InventoryRef {
	out := append([]v1.InventoryRef(nil), a...)
	for _, r := range b {
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}

// ApplyBindings writes the binding Secrets (name -> data) into ns as the
// environment's apply ServiceAccount, so the manager itself needs no Secret
// access in workload namespaces. They are not part of the inventory: chart
// pruning never touches them, and they go with the namespace.
func (a *Applier) ApplyBindings(ctx context.Context, env *v1.Environment, ns string, bindings map[string]map[string][]byte) error {
	c, err := a.ImpersonatedClient(env, ns)
	if err != nil {
		return err
	}
	for name, data := range bindings {
		s := &corev1.Secret{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{
				LabelEnvUID: string(env.UID), "app.kubernetes.io/managed-by": "stackyard",
			}, Annotations: map[string]string{AnnotationSourceHash: DataHash(data)}},
			Type: corev1.SecretTypeOpaque,
			Data: data,
		}
		if err := a.apply(ctx, c, s); err != nil {
			return fmt.Errorf("apply binding Secret %q: %w", name, err)
		}
	}
	return nil
}

// AnnotationSourceHash on a binding Secret is a hash of its data, so that a
// changed source (a rotated external Secret) is visible without reading the
// values. Pods that already read the Secret are not restarted: they pick the
// change up when they next start, or when the chart reloads it.
const AnnotationSourceHash = "stackyard.dev/source-hash"

// DataHash is a stable hash of a Secret's data.
func DataHash(data map[string][]byte) string {
	h := sha256.New()
	for _, k := range slices.Sorted(maps.Keys(data)) {
		fmt.Fprintf(h, "%d:%s=%d:", len(k), k, len(data[k]))
		h.Write(data[k])
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// DeleteBinding deletes a binding Secret of env, as the environment's
// apply ServiceAccount. A missing Secret or namespace is success.
func (a *Applier) DeleteBinding(ctx context.Context, env *v1.Environment, ns, name string) error {
	c, err := a.ImpersonatedClient(env, ns)
	if err != nil {
		return err
	}
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	return client.IgnoreNotFound(c.Delete(ctx, s))
}
