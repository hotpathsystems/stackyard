package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// EnvironmentSpec picks a commit per component and a class per dependency.
type EnvironmentSpec struct {
	// SystemName names a System in the same namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="systemName is immutable"
	SystemName string `json:"systemName"`

	// v0.1 rejects Untrusted (reason UntrustedNotSupported).
	// +kubebuilder:default=Trusted
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="trust is immutable"
	Trust Trust `json:"trust,omitempty"`

	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="ttl must be positive"
	// +kubebuilder:validation:XValidation:rule="duration(self) <= duration('720h')",message="ttl must be at most 720h"
	// +optional
	TTL *metav1.Duration `json:"ttl,omitempty"`

	// Components overrides the System default per component name.
	// +kubebuilder:validation:MaxProperties=32
	// +kubebuilder:validation:XValidation:rule="self.all(k, k.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$') && k.size() <= 63)",message="keys must be DNS labels"
	// +optional
	Components map[string]ComponentOverride `json:"components,omitempty"`

	// Dependencies picks a DependencyClass per dependency name.
	// +kubebuilder:validation:MaxProperties=16
	// +kubebuilder:validation:XValidation:rule="self.all(k, k.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$') && k.size() <= 63)",message="keys must be DNS labels"
	// +optional
	Dependencies map[string]DependencyBinding `json:"dependencies,omitempty"`
}

// ComponentOverride pins a component. At most one of commit, ref, pullRequest;
// imageDigest may accompany any of them (or none, for the System default ref).
// +kubebuilder:validation:XValidation:rule="[has(self.commit), has(self.ref), has(self.pullRequest)].filter(x, x).size() <= 1",message="at most one of commit, ref, pullRequest may be set"
type ComponentOverride struct {
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{40}$`
	// +optional
	Commit string `json:"commit,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=200
	// +optional
	Ref string `json:"ref,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +optional
	PullRequest *int32 `json:"pullRequest,omitempty"`
	// ImageDigest overrides the digest resolved from image:sha-<commit>.
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +optional
	ImageDigest string `json:"imageDigest,omitempty"`
}

// DependencyBinding picks the cluster-scoped DependencyClass for a dependency.
type DependencyBinding struct {
	// +kubebuilder:validation:MinLength=1
	ClassName string `json:"className"`
}

// InventoryRef identifies an applied object, for pruning.
type InventoryRef struct {
	// +optional
	Group   string `json:"group,omitempty"`
	Version string `json:"version"`
	Kind    string `json:"kind"`
	Name    string `json:"name"`
}

// EnvironmentStatus is the observed state of an Environment.
type EnvironmentStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// Namespace is the environment's workload namespace.
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// +optional
	DesiredRevision string `json:"desiredRevision,omitempty"`
	// +optional
	AppliedRevision string `json:"appliedRevision,omitempty"`
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`
	// TTLAnchor is when the TTL clock started: the first reconcile with a ttl,
	// or the last change of spec.ttl or of the stackyard.dev/extend annotation.
	// expiresAt is TTLAnchor + spec.ttl.
	// +optional
	TTLAnchor *metav1.Time `json:"ttlAnchor,omitempty"`
	// ObservedTTL and ObservedExtend are the spec.ttl and stackyard.dev/extend
	// values TTLAnchor was set for; a difference re-anchors.
	// +optional
	ObservedTTL *metav1.Duration `json:"observedTTL,omitempty"`
	// +optional
	ObservedExtend string `json:"observedExtend,omitempty"`
	// LastWarningThreshold is the smallest time-to-expiry threshold (24h, 1h)
	// an ExpiringSoon Event was already emitted for.
	// +optional
	LastWarningThreshold *metav1.Duration `json:"lastWarningThreshold,omitempty"`
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=1000
	// +optional
	Inventory []InventoryRef `json:"inventory,omitempty"`
	// Dependencies records every dependency stackyard has started provisioning
	// for this Environment, written before the provider is first called. Teardown
	// deprovisions exactly these: the System, the DependencyClass choice in the
	// spec and the Revisions may all be gone (or changed) by then.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	// +optional
	Dependencies []ProvisionedDependency `json:"dependencies,omitempty"`
}

// ProvisionedDependency is a dependency, the class that provisioned it and a
// snapshot of that class's spec, so teardown targets what was provisioned
// even if the class has since been edited or deleted.
type ProvisionedDependency struct {
	Name      string              `json:"name"`
	ClassName string              `json:"className"`
	Class     DependencyClassSpec `json:"class"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="System",type=string,JSONPath=".spec.systemName"
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Namespace",type=string,JSONPath=".status.namespace"
// +kubebuilder:printcolumn:name="Expires",type=string,JSONPath=".status.expiresAt"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// Environment is an isolated instance of a System.
type Environment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitzero"`

	Spec   EnvironmentSpec   `json:"spec"`
	Status EnvironmentStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// EnvironmentList is a list of Environment.
type EnvironmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []Environment `json:"items"`
}

func init() { SchemeBuilder.Register(&Environment{}, &EnvironmentList{}) }
