package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ChartKind is a rendered kind a ChartPolicy can allow. The set is closed:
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

// ChartPolicySpec lets the charts of some Systems render RBAC objects.
// +kubebuilder:validation:XValidation:rule="!self.allowKinds.exists(k, k != 'ServiceAccount') || has(self.ceilingClusterRole)",message="ceilingClusterRole is required when Role, RoleBinding, ClusterRole or ClusterRoleBinding is allowed"
// +kubebuilder:validation:XValidation:rule="!has(self.ceilingClusterRole) || self.allowKinds.exists(k, k != 'ServiceAccount')",message="ceilingClusterRole must not be set when only ServiceAccount is allowed"
type ChartPolicySpec struct {
	Selector ChartPolicySelector `json:"selector"`

	// AllowKinds are the kinds charts of the selected Systems may render.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=5
	// +listType=set
	AllowKinds []ChartKind `json:"allowKinds"`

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
// +kubebuilder:printcolumn:name="Ceiling",type=string,JSONPath=".spec.ceilingClusterRole"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// ChartPolicy is an admin-owned grant of RBAC kinds to the charts of some Systems.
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
