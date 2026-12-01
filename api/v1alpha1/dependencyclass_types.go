package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// DependencyClassSpec describes how a kind of dependency is provisioned.
// +kubebuilder:validation:XValidation:rule="(self.type == 'postgres') == has(self.postgres) && (self.type == 'external') == has(self.external)",message="exactly one of postgres or external must be set, matching type"
type DependencyClassSpec struct {
	Type DependencyType `json:"type"`

	// MaxEnvironments caps Environments using this class.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxEnvironments *int32 `json:"maxEnvironments,omitempty"`

	// +optional
	Postgres *PostgresClassSpec `json:"postgres,omitempty"`
	// +optional
	External *ExternalClassSpec `json:"external,omitempty"`
}

// PostgresClassSpec provisions a logical database on a shared CloudNativePG cluster.
type PostgresClassSpec struct {
	// +kubebuilder:validation:MinLength=1
	ClusterName string `json:"clusterName"`
	// +kubebuilder:validation:MinLength=1
	ClusterNamespace string `json:"clusterNamespace"`
	// Template is an admin-provided template database to copy.
	// +optional
	Template string `json:"template,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +optional
	ConnectionLimit int32 `json:"connectionLimit,omitempty"`
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="duration must be positive"
	// +optional
	StatementTimeout *metav1.Duration `json:"statementTimeout,omitempty"`
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="duration must be positive"
	// +optional
	LockTimeout *metav1.Duration `json:"lockTimeout,omitempty"`
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="duration must be positive"
	// +optional
	IdleInTransactionSessionTimeout *metav1.Duration `json:"idleInTransactionSessionTimeout,omitempty"`
	// PoolerServiceName adds a second DSN to the binding.
	// +optional
	PoolerServiceName string `json:"poolerServiceName,omitempty"`
	// ReserveConnections is admission headroom on the cluster.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ReserveConnections int32 `json:"reserveConnections,omitempty"`
}

// ExternalClassSpec points at a pre-existing Secret holding the connection details.
type ExternalClassSpec struct {
	// +kubebuilder:validation:MinLength=1
	SecretName string `json:"secretName"`
	// +kubebuilder:validation:MinLength=1
	SecretNamespace string `json:"secretNamespace"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:selectablefield:JSONPath=".spec.type"
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=".spec.type"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// DependencyClass is an admin-owned recipe for satisfying a dependency.
type DependencyClass struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitzero"`

	Spec DependencyClassSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// DependencyClassList is a list of DependencyClass.
type DependencyClassList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []DependencyClass `json:"items"`
}

func init() { SchemeBuilder.Register(&DependencyClass{}, &DependencyClassList{}) }
