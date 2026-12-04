package controller

import (
	"fmt"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/github"
)

// A chart archive that is missing or refused at resolve time shows its own
// reason and retries on the ref interval, not as an opaque upstream error.
func TestResolveFailureChartArchive(t *testing.T) {
	r := &EnvironmentReconciler{}
	for _, tc := range []struct {
		err    error
		reason string
		wait   time.Duration
	}{
		{fmt.Errorf("component %q: %w", "web", &github.StatusError{Code: 404}), ReasonChartNotFound, refRetry},
		{fmt.Errorf("web: %w", github.ErrNoChart), ReasonChartNotFound, refRetry},
		{fmt.Errorf("web: %w", github.ErrBadArchive), ReasonChartRejected, refRetry},
		{fmt.Errorf("web: %w", &github.StatusError{Code: 403}), ReasonFetchUnauthorized, refRetry},
		{fmt.Errorf("web: %w", &github.StatusError{Code: 401}), ReasonFetchUnauthorized, refRetry},
		{fmt.Errorf("web: %w", &github.StatusError{Code: 429, RateLimited: true, RetryAfter: time.Hour}), v1.ReasonRateLimited, time.Hour},
		{fmt.Errorf("web: %w", &github.StatusError{Code: 403, RateLimited: true}), v1.ReasonRateLimited, refRetry},
	} {
		env := &v1.Environment{}
		res, err := r.resolveFailure(t.Context(), env, policyDecision{}, tc.err)
		c := meta.FindStatusCondition(env.Status.Conditions, CondResolved)
		if err != nil || res.RequeueAfter != tc.wait || c == nil || c.Reason != tc.reason {
			t.Errorf("%v: res %+v, err %v, condition %+v; want %s after %s", tc.err, res, err, c, tc.reason, tc.wait)
		}
	}
}
