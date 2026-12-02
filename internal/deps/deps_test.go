package deps

import (
	"errors"
	"fmt"
	"testing"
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
