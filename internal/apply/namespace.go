// Package apply provisions an environment's workload namespace and applies
// rendered objects into it with server-side apply, as the namespace's own
// stackyard-apply ServiceAccount.
package apply

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

const (
	FieldOwner = "stackyard"
	// ApplyServiceAccount is the SA objects are applied as; ApplyClusterRole
	// is the ClusterRole its RoleBinding points at.
	ApplyServiceAccount = "stackyard-apply"
	ApplyClusterRole    = "stackyard-env-apply"

	LabelEnvUID = "stackyard.dev/environment-uid"
	LabelEnv    = "stackyard.dev/environment"
	// LabelPreview carries PreviewLabel(namespace), the DNS label of the
	// namespace's preview host; the preview Ingress admission policy reads it
	// (CEL cannot hash). Only the manager writes namespaces.
	LabelPreview = "stackyard.dev/preview-label"
)

// PreviewLabel is the DNS label of an environment namespace's preview host:
// <PreviewLabel(ns)>.<preview domain>. 16 hex characters of sha256(namespace):
// 64 bits, unguessable (the namespace carries a hash of the Environment's UID),
// and keeps team and environment names out of DNS.
func PreviewLabel(ns string) string {
	sum := sha256.Sum256([]byte(ns))
	return hex.EncodeToString(sum[:])[:16]
}

// Preview is the preview Ingress setting; nil means previews are off. Each
// environment may claim only Host(namespace) (and, with Subdomains, one DNS
// label in front of it; with Prefixes, <p>-<label>.<domain>) on Class, with
// Annotations (exact keys) and Pinned (key=exact value), and only the ingress controller's pods
// (ControllerNamespace, ControllerPodLabels) may reach it, through
// allow-ingress-controller.
type Preview struct {
	Domain              string
	Class               string
	Annotations         []string
	Pinned              map[string][]string // see render.PreviewInput
	ControllerNamespace string
	ControllerPodLabels map[string]string
	Subdomains          bool
	Prefixes            bool
}

// Host is the preview host an environment in ns may claim; "" when previews are off.
func (p *Preview) Host(ns string) string {
	if p == nil || ns == "" {
		return ""
	}
	return PreviewLabel(ns) + "." + p.Domain
}

// Fingerprint identifies the settings an environment's Ingress is rendered
// against (domain, class, annotations, pinned values, subdomains, prefixes); "" when previews are off.
// A change means applied Ingresses are stale. Subdomains and Prefixes off hash as before
// the setting existed, so upgrading does not re-render every environment.
func (p *Preview) Fingerprint() string {
	if p == nil {
		return ""
	}
	s := p.Domain + "\x00" + p.Class + "\x00" + strings.Join(p.Annotations, ",")
	if p.Subdomains {
		s += "\x00subdomains"
	}
	if p.Prefixes {
		s += "\x00prefixes"
	}
	if len(p.Pinned) > 0 {
		var lines []string
		for _, k := range slices.Sorted(maps.Keys(p.Pinned)) {
			for _, v := range slices.Compact(slices.Sorted(slices.Values(p.Pinned[k]))) {
				lines = append(lines, k+"="+v)
			}
		}
		s += "\x00pinned\x00" + strings.Join(lines, "\n")
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// ErrNamespaceConflict means the workload namespace exists but was not
// created for this environment.
var ErrNamespaceConflict = errors.New("namespace exists and is not owned by this environment")

// DefaultQuota is the ResourceQuota applied to every workload namespace
// unless Applier.Quota is set.
func DefaultQuota() corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourcePods:                   resource.MustParse("50"),
		corev1.ResourceRequestsCPU:            resource.MustParse("8"),
		corev1.ResourceRequestsMemory:         resource.MustParse("16Gi"),
		corev1.ResourceLimitsCPU:              resource.MustParse("16"),
		corev1.ResourceLimitsMemory:           resource.MustParse("32Gi"),
		corev1.ResourceRequestsStorage:        resource.MustParse("50Gi"),
		corev1.ResourcePersistentVolumeClaims: resource.MustParse("20"),
		corev1.ResourceServicesLoadBalancers:  resource.MustParse("0"),
		corev1.ResourceServicesNodePorts:      resource.MustParse("0"),
		"count/secrets":                       resource.MustParse("100"),
		"count/ingresses.networking.k8s.io":   resource.MustParse("5"),
	}
}

// Applier owns the manager-side writes. Client must be able to server-side
// apply namespaces and the guardrail objects; Config is the base config the
// impersonating clients are derived from.
type Applier struct {
	Client client.Client
	Reader client.Reader // uncached reads; Client when nil
	Config *rest.Config
	Scheme *runtime.Scheme
	Quota  corev1.ResourceList // DefaultQuota() when nil
	// Preview is the preview Ingress setting; nil when previews are off.
	Preview *Preview

	mu      sync.Mutex
	clients map[types.UID]cachedClient
	grants  map[types.UID]cachedGrants // last converged by EnsureGrants
	base    *http.Client
}

// NamespaceName is sy-<8 hex of sha256(uid)>-<environment name>, at most 63
// characters and a valid DNS label.
func NamespaceName(uid types.UID, name string) string {
	sum := sha256.Sum256([]byte(uid))
	name = strings.ReplaceAll(name, ".", "-")
	const room = 63 - len("sy-12345678-")
	if len(name) > room {
		name = name[:room]
	}
	return strings.TrimRight("sy-"+hex.EncodeToString(sum[:4])+"-"+name, "-")
}

// apply server-side applies obj (typed or unstructured) as field owner stackyard.
func (a *Applier) apply(ctx context.Context, c client.Client, obj runtime.Object) error {
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return fmt.Errorf("convert to unstructured: %w", err)
	}
	return c.Apply(ctx, client.ApplyConfigurationFromUnstructured(&unstructured.Unstructured{Object: m}),
		client.FieldOwner(FieldOwner), client.ForceOwnership)
}

// EnsureNamespace creates or converges the workload namespace and its
// guardrails, and returns the namespace name. egress is what the environment's
// dependencies need reachable (allow-dependencies). It fails with
// ErrNamespaceConflict if the namespace exists without this environment's UID label.
func (a *Applier) EnsureNamespace(ctx context.Context, env *v1.Environment, egress []networkingv1.NetworkPolicyEgressRule, podSecurity v1.PodSecurityLevel) (string, error) {
	if podSecurity == "" {
		podSecurity = v1.PodSecurityRestricted
	}
	ns := NamespaceName(env.UID, env.Name)
	var reader client.Reader = a.Client
	if a.Reader != nil {
		reader = a.Reader
	}
	var existing corev1.Namespace
	switch err := reader.Get(ctx, types.NamespacedName{Name: ns}, &existing); {
	case apierrors.IsNotFound(err):
	case err != nil:
		return "", fmt.Errorf("get namespace %q: %w", ns, err)
	case existing.Labels[LabelEnvUID] != string(env.UID):
		return "", fmt.Errorf("%w: %q", ErrNamespaceConflict, ns)
	}

	// The env-uid label is what the manager's label-scoped cache and guardrail watches select on.
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{LabelEnvUID: string(env.UID)}}
	}
	quota := a.Quota
	if quota == nil {
		quota = DefaultQuota()
	}
	allPods := metav1.LabelSelector{}
	dnsPorts := []networkingv1.NetworkPolicyPort{
		{Protocol: ptr.To(corev1.ProtocolUDP), Port: ptr.To(intstr.FromInt32(53))},
		{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(53))},
	}
	objs := []runtime.Object{
		&corev1.Namespace{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
			ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: map[string]string{
				LabelEnvUID:                          string(env.UID),
				LabelEnv:                             truncateLabel(env.Namespace + "." + env.Name),
				LabelPreview:                         PreviewLabel(ns),
				"pod-security.kubernetes.io/enforce": string(podSecurity),
				"pod-security.kubernetes.io/enforce-version": "latest",
				// Under baseline, restricted violations still show as warnings and audit events.
				"pod-security.kubernetes.io/warn":  "restricted",
				"pod-security.kubernetes.io/audit": "restricted",
			}},
		},
		&networkingv1.NetworkPolicy{
			TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
			ObjectMeta: meta("default-deny"),
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: allPods,
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			},
		},
		&networkingv1.NetworkPolicy{
			TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
			ObjectMeta: meta("allow-same-namespace"),
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: allPods,
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
				Ingress:     []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{{PodSelector: &allPods}}}},
				Egress:      []networkingv1.NetworkPolicyEgressRule{{To: []networkingv1.NetworkPolicyPeer{{PodSelector: &allPods}}}},
			},
		},
		&networkingv1.NetworkPolicy{
			TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
			ObjectMeta: meta("allow-dns"),
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: allPods,
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
				Egress: []networkingv1.NetworkPolicyEgressRule{{
					To: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "kube-system"}},
						PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"k8s-app": "kube-dns"}},
					}},
					Ports: dnsPorts,
				}},
			},
		},
		// Always applied, so removing the last dependency empties it (it allows nothing when egress is empty).
		&networkingv1.NetworkPolicy{
			TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
			ObjectMeta: meta("allow-dependencies"),
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: allPods,
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
				Egress:      egress,
			},
		},
		// Always applied, so turning previews off empties it.
		&networkingv1.NetworkPolicy{
			TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
			ObjectMeta: meta("allow-ingress-controller"),
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: allPods,
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
				Ingress:     a.previewIngress(),
			},
		},
		&corev1.ResourceQuota{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ResourceQuota"},
			ObjectMeta: meta("stackyard-quota"),
			Spec:       corev1.ResourceQuotaSpec{Hard: quota},
		},
		&corev1.LimitRange{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "LimitRange"},
			ObjectMeta: meta("stackyard-defaults"),
			Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
				Type:           corev1.LimitTypeContainer,
				DefaultRequest: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
				Default:        corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("512Mi")},
				Max:            corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("8Gi")},
			}}},
		},
		&corev1.ServiceAccount{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"},
			ObjectMeta: meta(ApplyServiceAccount),
		},
		&rbacv1.RoleBinding{
			TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"},
			ObjectMeta: meta(ApplyServiceAccount),
			RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: ApplyClusterRole},
			Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: ApplyServiceAccount, Namespace: ns}},
		},
	}
	for _, o := range objs {
		if err := a.apply(ctx, a.Client, o); err != nil {
			return "", fmt.Errorf("apply %T: %w", o, err)
		}
	}
	return ns, nil
}

// previewIngress is allow-ingress-controller's rules: one peer selecting the
// controller's pods in its namespace (both selectors in one peer, so other
// pods there get nothing), or no rules at all when previews are off. Never a
// rule with an empty From: that would admit every source.
func (a *Applier) previewIngress() []networkingv1.NetworkPolicyIngressRule {
	p := a.Preview
	if p == nil || p.ControllerNamespace == "" || len(p.ControllerPodLabels) == 0 {
		return nil
	}
	return []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: p.ControllerNamespace}},
		PodSelector:       &metav1.LabelSelector{MatchLabels: p.ControllerPodLabels},
	}}}}
}

// truncateLabel makes s a valid label value (at most 63 characters, starting
// and ending alphanumeric).
func truncateLabel(s string) string {
	if len(s) > 63 {
		s = s[:63]
	}
	return strings.Trim(s, "-_.")
}
