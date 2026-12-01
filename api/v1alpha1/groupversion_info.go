// Package v1alpha1 contains the stackyard.dev/v1alpha1 API types.
//
// +kubebuilder:object:generate=true
// +groupName=stackyard.dev
package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	GroupVersion  = schema.GroupVersion{Group: "stackyard.dev", Version: "v1alpha1"}
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}
	AddToScheme   = SchemeBuilder.AddToScheme
)

// Condition types set on Environment.status.conditions.
const (
	ConditionResolved          = "Resolved"
	ConditionDependenciesReady = "DependenciesReady"
	ConditionDeployed          = "Deployed"
	ConditionReady             = "Ready"
	ConditionExpired           = "Expired"
)

// Condition reasons.
const (
	ReasonResolutionNotImplemented = "ResolutionNotImplemented"
	ReasonRenderRejected           = "RenderRejected"
	ReasonOperatorMissing          = "OperatorMissing"
	ReasonRateLimited              = "RateLimited"
	ReasonClassNotAllowed          = "ClassNotAllowed"
	ReasonCapacityExceeded         = "CapacityExceeded"
	ReasonUntrustedNotSupported    = "UntrustedNotSupported"
)

// Trust says whether an Environment may run code from untrusted (fork) sources.
// +kubebuilder:validation:Enum=Trusted;Untrusted
type Trust string

const (
	TrustTrusted   Trust = "Trusted"
	TrustUntrusted Trust = "Untrusted"
)

// DependencyType is the kind of a dependency or the class that satisfies it.
// +kubebuilder:validation:Enum=postgres;external
type DependencyType string

const (
	DependencyTypePostgres DependencyType = "postgres"
	DependencyTypeExternal DependencyType = "external"
)
