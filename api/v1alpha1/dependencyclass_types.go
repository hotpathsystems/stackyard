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

// +kubebuilder:validation:XValidation:rule="has(self.connection) != (has(self.clusterName) || has(self.clusterNamespace))",message="exactly one of connection or clusterName+clusterNamespace must be set"
// +kubebuilder:validation:XValidation:rule="has(self.connection) || (has(self.clusterName) && has(self.clusterNamespace))",message="clusterName and clusterNamespace must be set together"
// +kubebuilder:validation:XValidation:rule="!has(self.connection) || (has(self.egress) && size(self.egress) > 0)",message="connection requires a non-empty egress"
// +kubebuilder:validation:XValidation:rule="!has(self.connection) || !has(self.poolerServiceName)",message="connection does not support poolerServiceName"
// +kubebuilder:validation:XValidation:rule="has(self.connection) || !has(self.egress)",message="egress is only valid with connection"
// PostgresClassSpec provisions a logical database per postgres dependency of an
// Environment, either on a
// shared CloudNativePG cluster (clusterName and clusterNamespace) or on any
// Postgres reachable with an admin connection Secret (connection and egress:
// Cloud SQL, AlloyDB, RDS, a plain server).
type PostgresClassSpec struct {
	// ClusterName and ClusterNamespace name the CloudNativePG Cluster. Both, and only when connection is unset.
	// +kubebuilder:validation:MinLength=1
	// +optional
	ClusterName string `json:"clusterName,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +optional
	ClusterNamespace string `json:"clusterNamespace,omitempty"`
	// Connection selects direct mode: the Secret holds an admin connection
	// (required: host, username, password, ca.crt; optional: port (default
	// 5432), database (default postgres), tlsServerName, sslmode).
	// +optional
	Connection *PostgresConnection `json:"connection,omitempty"`
	// Egress lists the destinations Environment pods may reach (direct mode):
	// the managed instance is outside the cluster, and every environment
	// namespace is default-deny.
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +optional
	Egress []ExternalEgress `json:"egress,omitempty"`
	// Template is an admin-provided template database to copy.
	// +optional
	Template string `json:"template,omitempty"`
	// ConnectionLimit is the connection limit of the role created for each
	// postgres dependency of an Environment. It counts against the cluster's connection budget. Defaults to 10.
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=1
	// +optional
	ConnectionLimit int32 `json:"connectionLimit,omitempty"`
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1ms')",message="duration must be at least 1ms"
	// +optional
	StatementTimeout *metav1.Duration `json:"statementTimeout,omitempty"`
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1ms')",message="duration must be at least 1ms"
	// +optional
	LockTimeout *metav1.Duration `json:"lockTimeout,omitempty"`
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1ms')",message="duration must be at least 1ms"
	// +optional
	IdleInTransactionSessionTimeout *metav1.Duration `json:"idleInTransactionSessionTimeout,omitempty"`
	// PoolerServiceName adds a second DSN to the binding. CloudNativePG mode
	// only. Rejected with connection.
	// +optional
	PoolerServiceName string `json:"poolerServiceName,omitempty"`
	// ReserveConnections is admission headroom on the cluster, on top of
	// PostgreSQL's superuser_reserved_connections and reserved_connections on
	// PostgreSQL 16+. It must cover everything that connects outside
	// stackyard's roles: the operator, replication, poolers and monitoring.
	// Defaults to 10.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ReserveConnections *int32 `json:"reserveConnections,omitempty"`
}

// PostgresConnection names the admin connection Secret of a direct-mode class.
type PostgresConnection struct {
	// +kubebuilder:validation:MinLength=1
	SecretName string `json:"secretName"`
	// +kubebuilder:validation:MinLength=1
	SecretNamespace string `json:"secretNamespace"`
}

// ExternalClassSpec points at a pre-existing Secret holding the connection details.
type ExternalClassSpec struct {
	// +kubebuilder:validation:MinLength=1
	SecretName string `json:"secretName"`
	// +kubebuilder:validation:MinLength=1
	SecretNamespace string `json:"secretNamespace"`
	// Egress lists the destinations Environment pods may reach. The default-deny
	// NetworkPolicy in every environment namespace otherwise blocks the
	// external endpoint.
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +optional
	Egress []ExternalEgress `json:"egress,omitempty"`
}

// ExternalEgress allows TCP egress to one CIDR on the listed ports.
type ExternalEgress struct {
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="isCIDR(self)",message="must be a CIDR"
	// +kubebuilder:validation:XValidation:rule="!isCIDR(self) || cidr(self).prefixLength() > 0",message="must not be a /0 (everything)"
	// +kubebuilder:validation:XValidation:rule="!isCIDR(self) || cidr(self).ip().family() != 4 || !(cidr(self).containsCIDR('169.254.0.0/16') || cidr('169.254.0.0/16').containsCIDR(self))",message="must not overlap link-local 169.254.0.0/16 (cloud metadata)"
	// +kubebuilder:validation:XValidation:rule="!isCIDR(self) || cidr(self).ip().family() != 6 || !(cidr(self).containsCIDR('fe80::/10') || cidr('fe80::/10').containsCIDR(self))",message="must not overlap link-local fe80::/10"
	// +kubebuilder:validation:XValidation:rule="!isCIDR(self) || cidr(self).ip().family() != 4 || !(cidr(self).containsCIDR('127.0.0.0/8') || cidr('127.0.0.0/8').containsCIDR(self))",message="must not overlap loopback 127.0.0.0/8"
	// +kubebuilder:validation:XValidation:rule="!isCIDR(self) || cidr(self).ip().family() != 6 || !(cidr(self).containsCIDR('::/80') || cidr('::/80').containsCIDR(self))",message="must not overlap ::/80 (IPv6 loopback and the space containing IPv4-mapped ::ffff:0:0/96)"
	CIDR string `json:"cidr"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:Minimum=1
	// +kubebuilder:validation:items:Maximum=65535
	// +listType=set
	Ports []int32 `json:"ports"`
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
