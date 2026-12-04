package v1alpha1

import (
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// ParseCustomKind splits a CustomKind.Kind key, "group/version/Kind". ok is
// false unless it has exactly three non-empty parts and the group is a custom
// group (see IsCustomGroup), so a built-in kind can never parse.
func ParseCustomKind(key string) (gvk schema.GroupVersionKind, ok bool) {
	parts := strings.Split(key, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" || !IsCustomGroup(parts[0]) {
		return schema.GroupVersionKind{}, false
	}
	return schema.GroupVersionKind{Group: parts[0], Version: parts[1], Kind: parts[2]}, true
}

// IsCustomGroup reports whether group can hold a ChartPolicy custom kind: it
// has a dot and is not a built-in Kubernetes group (*.k8s.io other than
// *.x-k8s.io, and *.kubernetes.io) or stackyard.dev. Keep in sync with the
// CustomKind.Kind validation.
func IsCustomGroup(group string) bool {
	under := func(suffix string) bool { return group == suffix || strings.HasSuffix(group, "."+suffix) }
	switch {
	case !strings.Contains(group, "."):
		return false
	case under("x-k8s.io"):
		return true
	case under("k8s.io"), under("kubernetes.io"), under("stackyard.dev"):
		return false
	}
	return true
}

// ChartKind is a built-in RBAC kind a ChartPolicy can allow. The set is
// closed; namespaced custom resources are allowed through customKinds instead.
// CRDs, webhooks and other cluster-scoped kinds can never be allowed.
// +kubebuilder:validation:Enum=ServiceAccount;Role;RoleBinding;ClusterRole;ClusterRoleBinding
type ChartKind string

const (
	ChartKindServiceAccount     ChartKind = "ServiceAccount"
	ChartKindRole               ChartKind = "Role"
	ChartKindRoleBinding        ChartKind = "RoleBinding"
	ChartKindClusterRole        ChartKind = "ClusterRole"
	ChartKindClusterRoleBinding ChartKind = "ClusterRoleBinding"
)

// LabelCeiling must be "true" on a ceiling ClusterRole; the manager ignores
// (and fails closed on) a ceiling without it.
const LabelCeiling = "stackyard.dev/ceiling"

// CeilingPrefix is what a ChartPolicy ceiling ClusterRole's name must start with.
const CeilingPrefix = "stackyard-ceiling-"

// ChartPolicySpec lets the charts of some Systems render RBAC objects and
// namespaced custom resources.
// +kubebuilder:validation:XValidation:rule="has(self.allowKinds) || has(self.customKinds)",message="at least one of allowKinds or customKinds is required"
// +kubebuilder:validation:XValidation:rule="!has(self.allowKinds) || !self.allowKinds.exists(k, k != 'ServiceAccount') || has(self.ceilingClusterRole)",message="ceilingClusterRole is required when Role, RoleBinding, ClusterRole or ClusterRoleBinding is allowed"
// +kubebuilder:validation:XValidation:rule="!has(self.customKinds) || has(self.ceilingClusterRole)",message="ceilingClusterRole is required when customKinds is set"
// +kubebuilder:validation:XValidation:rule="!has(self.ceilingClusterRole) || has(self.customKinds) || (has(self.allowKinds) && self.allowKinds.exists(k, k != 'ServiceAccount'))",message="ceilingClusterRole must not be set when only ServiceAccount is allowed"
type ChartPolicySpec struct {
	Selector ChartPolicySelector `json:"selector"`

	// AllowKinds are the built-in RBAC kinds charts of the selected Systems may render.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=5
	// +listType=set
	// +optional
	AllowKinds []ChartKind `json:"allowKinds,omitempty"`

	// CustomKinds are namespaced custom resources charts of the selected
	// Systems may render, each fenced by admin-written CEL rules. The ceiling
	// ClusterRole must grant the apply identity get, create, patch and delete
	// on them; a chart's own Roles and ClusterRoles may never grant their API groups.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=kind
	// +optional
	CustomKinds []CustomKind `json:"customKinds,omitempty"`

	// CeilingClusterRole is the most any environment of the selected Systems
	// can grant: its apply identity holds exactly this role, so Kubernetes'
	// RBAC escalation check refuses anything larger.
	//
	// The ClusterRole must carry the label stackyard.dev/ceiling=true and must
	// not have an aggregationRule, a `*` in apiGroups, resources or verbs, the
	// verbs escalate, bind or impersonate, or any nonResourceURLs. Otherwise the
	// System is Resolved=False/PolicyCeilingInvalid and its grants are removed.
	// +kubebuilder:validation:MinLength=19
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:XValidation:rule="self.startsWith('stackyard-ceiling-')",message="must start with stackyard-ceiling-"
	// +optional
	CeilingClusterRole string `json:"ceilingClusterRole,omitempty"`

	// BindableClusterRoles names existing ClusterRoles that a chart's
	// RoleBinding may reference. The binding is namespaced, so the grant stays
	// in the environment namespace. A ClusterRoleBinding may never reference
	// them. The ceiling must itself grant everything these roles hold,
	// because Kubernetes' escalation check applies to the apply identity.
	// +kubebuilder:validation:MaxItems=16
	// +listType=set
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:items:XValidation:rule="!self.startsWith('stackyard-') && !self.startsWith('system:') && !self.endsWith('-ceiling') && !self.endsWith('-rbac-writer') && !(self in ['cluster-admin', 'admin', 'edit'])",message="must not be a reserved name (stackyard-*, system:*, *-ceiling, *-rbac-writer, cluster-admin, admin, edit)"
	// +optional
	BindableClusterRoles []string `json:"bindableClusterRoles,omitempty"`

	// PodSecurity is the Pod Security Standard the environment namespace
	// enforces: restricted (the default) or baseline, for workloads whose
	// pods cannot meet restricted, such as a chart with no securityContext
	// setting or a pod with an injected sidecar. When the matching policies
	// disagree, baseline wins.
	// +optional
	PodSecurity PodSecurityLevel `json:"podSecurity,omitempty"`
}

// PodSecurityLevel is a Pod Security Standard enforce level.
// +kubebuilder:validation:Enum=restricted;baseline
type PodSecurityLevel string

const (
	PodSecurityRestricted PodSecurityLevel = "restricted"
	PodSecurityBaseline   PodSecurityLevel = "baseline"
)

// CustomKind allows one namespaced custom resource kind.
type CustomKind struct {
	// Kind is "<group>/<version>/<Kind>", e.g. external-secrets.io/v1/ExternalSecret.
	// Built-in groups (*.k8s.io except *.x-k8s.io, and *.kubernetes.io) and
	// stackyard.dev cannot be allowed here.
	// +kubebuilder:validation:MaxLength=317
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)+/v[0-9]+((alpha|beta)[0-9]+)?/[A-Z][A-Za-z0-9]{0,62}$`
	// +kubebuilder:validation:XValidation:rule="!self.matches('^([^/]*[.])?(k8s|kubernetes)[.]io/') || self.matches('^([^/]*[.])?x-k8s[.]io/')",message="built-in Kubernetes API groups cannot be allowed as custom kinds"
	// +kubebuilder:validation:XValidation:rule="!self.matches('^([^/]*[.])?stackyard[.]dev/')",message="stackyard.dev kinds cannot be allowed"
	Kind string `json:"kind"`

	// Rules must all evaluate to true for every object of this kind a chart
	// renders. Each is a CEL expression over object (the rendered object, its
	// metadata.namespace already set to the environment namespace),
	// environment, system ("<namespace>/<name>"), previewHost and
	// previewDomain ("" when preview Ingress is off). A rule that errors fails.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	Rules []CustomKindRule `json:"rules"`

	// Ready is a CEL expression over object only (the live object) that is
	// true when it is ready; an expression that errors is not ready. Empty:
	// ready when it has no Ready condition or it is True; malformed
	// conditions are not ready. Set it for kinds whose operator writes status
	// after creation: the default treats an object with no conditions yet as
	// ready.
	// +kubebuilder:validation:MaxLength=4096
	// +optional
	Ready string `json:"ready,omitempty"`
}

// CustomKindRule is one CEL check on a custom resource.
type CustomKindRule struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	Expression string `json:"expression"`
	// Message is shown to the chart's owners when the rule fails.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Message string `json:"message"`
}

// ChartPolicySelector picks Systems by namespace and, optionally, name.
type ChartPolicySelector struct {
	// Namespaces are the System namespaces the policy applies to.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +listType=set
	Namespaces []string `json:"namespaces"`
	// Systems narrows the policy to Systems with these names in those namespaces.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +listType=set
	// +optional
	Systems []string `json:"systems,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Namespaces",type=string,JSONPath=".spec.selector.namespaces"
// +kubebuilder:printcolumn:name="Kinds",type=string,JSONPath=".spec.allowKinds"
// +kubebuilder:printcolumn:name="Custom",type=string,JSONPath=".spec.customKinds[*].kind",priority=1
// +kubebuilder:printcolumn:name="Ceiling",type=string,JSONPath=".spec.ceilingClusterRole"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// ChartPolicy is an admin-owned grant of RBAC kinds and custom resources to the charts of some Systems.
type ChartPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitzero"`

	Spec ChartPolicySpec `json:"spec"`
}

// +kubebuilder:object:root=true

// ChartPolicyList is a list of ChartPolicy.
type ChartPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ChartPolicy `json:"items"`
}

func init() { SchemeBuilder.Register(&ChartPolicy{}, &ChartPolicyList{}) }
