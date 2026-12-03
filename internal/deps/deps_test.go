package deps

import (
	"errors"
	"fmt"
	"testing"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

func TestErrorIsNilSafeAndUnwraps(t *testing.T) {
	if got := (&Error{Reason: "DependencyFailed"}).Error(); got != "DependencyFailed" {
		t.Errorf("Error() with no wrapped error = %q, want the reason", got)
	}
	cause := errors.New("boom")
	e := Errorf("OperatorMissing", "reading %s: %w", "crd", cause)
	if e.Error() != "reading crd: boom" || !errors.Is(e, cause) {
		t.Errorf("Errorf = %v", e)
	}
	var de *Error
	if !errors.As(fmt.Errorf("provision: %w", e), &de) || de.Reason != "OperatorMissing" {
		t.Errorf("errors.As through a wrap = %v", de)
	}
}

func TestPendingErrorIsDistinctFromFailure(t *testing.T) {
	var err error = &PendingError{Message: "Database x: not applied yet"}
	var pe *PendingError
	var de *Error
	if !errors.As(fmt.Errorf("w: %w", err), &pe) || pe.Message != "Database x: not applied yet" || errors.As(err, &de) {
		t.Errorf("pending must be recognisable and not be a *Error: %v", err)
	}
}

func TestEgressRules(t *testing.T) {
	got := EgressRules([]v1.ExternalEgress{{CIDR: "10.1.0.0/16", Ports: []int32{5432, 6432}}, {CIDR: "2001:db8::/32", Ports: []int32{5432}}})
	if len(got) != 2 || got[0].To[0].IPBlock.CIDR != "10.1.0.0/16" || len(got[0].Ports) != 2 || got[0].Ports[1].Port.IntValue() != 6432 || got[1].To[0].IPBlock.CIDR != "2001:db8::/32" {
		t.Fatalf("EgressRules = %+v", got)
	}
	if p := got[0].Ports[0].Protocol; p == nil || *p != "TCP" {
		t.Errorf("protocol = %v, want TCP", p)
	}
	if n := len(EgressRules(nil)); n != 0 {
		t.Errorf("nil egress: %d rules", n)
	}
}
