package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// EnvironmentSpec picks a commit per component and a class per dependency.
type EnvironmentSpec struct {
	// SystemName names a System in the same namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="systemName is immutable"
	SystemName string `json:"systemName"`

	// Trust is Trusted: v0.1 does not support Untrusted (fork) sources. The
	// enum and immutability stay so that v0.3 can add the value without a
	// schema break; the controller also refuses it (UntrustedNotSupported).
	// +kubebuilder:default=Trusted
	// +kubebuilder:validation:XValidation:rule="self == 'Trusted'",message="Untrusted is not supported in v0.1"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="trust is immutable"
	Trust Trust `json:"trust,omitempty"`

	// TTL is how long the Environment lives from when the clock starts (the
	// first reconcile, or the last change of ttl or of the stackyard.dev/extend
	// annotation); after that it is deleted unless annotated stackyard.dev/pinned.
	// Unset: it never expires.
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
	// Commit pins the component to this 40-hex commit SHA.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{40}$`
	// +optional
	Commit string `json:"commit,omitempty"`
	// Ref is a branch or tag, resolved to a commit when the Environment is reconciled.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=200
	// +optional
	Ref string `json:"ref,omitempty"`
	// PullRequest pins the head commit of this pull request; the head must be
	// in the base repository (fork PRs are refused).
	// +kubebuilder:validation:Minimum=1
	// +optional
	PullRequest *int32 `json:"pullRequest,omitempty"`
	// ImageDigest overrides the digest otherwise resolved from the image tag
	// for the commit (sha-<commit> unless the manager's --image-tag-template
	// changes it).
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +optional
	ImageDigest string `json:"imageDigest,omitempty"`
}

// DependencyBinding picks the cluster-scoped DependencyClass for a dependency.
type DependencyBinding struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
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
	// KnownOverrides are the spec's component and dependency keys
	// ("components/<name>", "dependencies/<name>") at the last successful
	// resolve. A key the System doesn't define is ignored if it is listed
	// here (the System dropped it since) and refused otherwise (a typo).
	// +listType=set
	// +kubebuilder:validation:MaxItems=48
	// +optional
	KnownOverrides []string `json:"knownOverrides,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// Namespace is the environment's workload namespace.
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// Host is the preview host its applied Ingress serves
	// (<sha256(namespace)[:16]>.<preview domain>); empty without one.
	// +optional
	Host string `json:"host,omitempty"`
	// AppliedPreview fingerprints the preview Ingress settings (domain, class,
	// annotations, subdomains, prefixes) of the last successful apply; "" when previews were off. A
	// difference re-renders, and deletes the Ingresses applied under the old ones.
	// +optional
	AppliedPreview string `json:"appliedPreview,omitempty"`
	// AppliedPolicy fingerprints the ChartPolicy custom kinds (kind, rules,
	// ready) of the last successful apply; "" when there were none. A difference
	// re-renders, so a tightened rule reaches environments already deployed.
	// +optional
	AppliedPolicy string `json:"appliedPolicy,omitempty"`
	// +optional
	DesiredRevision string `json:"desiredRevision,omitempty"`
	// +optional
	AppliedRevision string `json:"appliedRevision,omitempty"`
	// +optional
	ExpiryTime *metav1.Time `json:"expiryTime,omitempty"`
	// TTLAnchorTime is when the TTL clock started: the first reconcile with a ttl,
	// or the last change of spec.ttl or of the stackyard.dev/extend annotation.
	// ExpiryTime is TTLAnchorTime + spec.ttl.
	// +optional
	TTLAnchorTime *metav1.Time `json:"ttlAnchorTime,omitempty"`
	// ObservedTTL and ObservedExtend are the spec.ttl and stackyard.dev/extend
	// values TTLAnchorTime was set for; a difference re-anchors.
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
	// +listType=map
	// +listMapKey=name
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
	// ScopedNames is set by the controller and must not be edited. True means
	// the provider names what it creates from the Environment and this
	// dependency's name. False or omitted means the legacy name, derived from
	// the Environment alone: records written by earlier releases read that way
	// and keep their names, so an upgrade never re-provisions or drops them.
	// +optional
	ScopedNames bool `json:"scopedNames,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="System",type=string,JSONPath=".spec.systemName"
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Namespace",type=string,JSONPath=".status.namespace"
// +kubebuilder:printcolumn:name="Host",type=string,JSONPath=".status.host"
// +kubebuilder:printcolumn:name="Expires",type=string,JSONPath=".status.expiryTime"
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
