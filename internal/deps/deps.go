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

	networkingv1 "k8s.io/api/networking/v1"

	v1 "github.com/Jacobbrewer1/stackyard/api/v1alpha1"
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

// Registry maps a class type to its provider.
type Registry map[v1.DependencyType]Provider
