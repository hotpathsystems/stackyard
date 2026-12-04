// Package deps defines what a dependency provider is. Providers create the
// backing resource (a database, a copied Secret) outside the environment
// namespace and return the data for the binding Secret; the controller writes
// that Secret into the environment namespace itself, as the environment's own
// ServiceAccount, so providers never need access to workload namespaces.
package deps

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

// Error is a provider failure with the condition reason it maps to (one of
// the v1alpha1.Reason constants).
type Error struct {
	Reason string
	Err    error
}

func (e *Error) Error() string {
	if e.Err == nil {
		return e.Reason
	}
	return e.Err.Error()
}
func (e *Error) Unwrap() error { return e.Err }

// Errorf returns an *Error with the given reason.
func Errorf(reason, format string, args ...any) *Error {
	return &Error{Reason: reason, Err: fmt.Errorf(format, args...)}
}

// ErrPending is returned by Deprovision while teardown is waiting on
// something asynchronous; the caller retries shortly.
var ErrPending = errors.New("deprovision pending")

// Request identifies one dependency of one Environment.
type Request struct {
	Env   *v1.Environment
	Dep   v1.RevisionDependency
	Class v1.DependencyClass
	// ScopedNames reports that what the provider creates is named from the
	// Environment and the dependency's name. It is false for a dependency
	// recorded by a release that named things from the Environment alone: those
	// keep their names, so an upgrade never re-provisions them.
	ScopedNames bool
}

// PendingError is returned by Provision while the dependency is still being
// created; Message says what is awaited. It is not a failure: the controller
// reports DependencyProvisioning and polls.
type PendingError struct{ Message string }

func (e *PendingError) Error() string { return e.Message }

// Provider provisions one class type. Every method is idempotent and safe to
// call after a crash; NotFound counts as success in Deprovision.
type Provider interface {
	// Preflight reports a missing operator or CRD, or an unusable backing
	// resource, as an *Error with reason OperatorMissing or DependencyFailed.
	Preflight(ctx context.Context, class v1.DependencyClass) error
	// Provision creates what is missing and returns the data for the binding
	// Secret once the dependency is ready. While it is not, the error is a
	// *PendingError; other failures are *Error.
	Provision(ctx context.Context, req Request) (map[string][]byte, error)
	// Deprovision removes everything Provision created, or returns ErrPending
	// (wrapped is fine) while that is still in progress.
	Deprovision(ctx context.Context, req Request) error
	// Existing names what Deprovision would remove and that exists right now,
	// for the Event recorded when teardown is skipped (orphan-on-delete).
	Existing(ctx context.Context, req Request) ([]string, error)
	// Egress lists the NetworkPolicy egress rules pods need to reach the
	// dependency. It does no I/O.
	Egress(class v1.DependencyClass) []networkingv1.NetworkPolicyEgressRule
}

// Noter is implemented by providers that can attach a warning to a dependency
// that is ready (something the admin should know, but that does not stop the
// environment). Notice does no I/O.
type Noter interface {
	Notice(req Request) string
}

// Registry maps a class type to its provider.
type Registry map[v1.DependencyType]Provider

// EgressRules turns declared egress destinations into NetworkPolicy rules:
// TCP to each CIDR on its ports.
func EgressRules(egress []v1.ExternalEgress) []networkingv1.NetworkPolicyEgressRule {
	var rules []networkingv1.NetworkPolicyEgressRule
	for _, e := range egress {
		r := networkingv1.NetworkPolicyEgressRule{To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: e.CIDR}}}}
		for _, port := range e.Ports {
			r.Ports = append(r.Ports, networkingv1.NetworkPolicyPort{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(port))})
		}
		rules = append(rules, r)
	}
	return rules
}
