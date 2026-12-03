package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

const (
	// AnnotationExtend restarts the TTL clock whenever its value changes (any string).
	AnnotationExtend = "stackyard.dev/extend"
	// AnnotationPinned, set to "true", keeps an expired Environment from being deleted.
	AnnotationPinned = "stackyard.dev/pinned"

	CondExpired = "Expired"
)

// expiryWarnings are the times before expiry at which ExpiringSoon is emitted, largest first.
var expiryWarnings = []time.Duration{24 * time.Hour, time.Hour}

func pinned(env *v1.Environment) bool { return env.Annotations[AnnotationPinned] == "true" }

// ttlStale reports whether the stored anchor does not belong to the current
// spec.ttl and extend annotation (or was never set), so the clock must restart.
// env.Spec.TTL must be set.
func ttlStale(env *v1.Environment) bool {
	s := &env.Status
	return s.TTLAnchorTime == nil || s.ObservedTTL == nil || s.ObservedTTL.Duration != env.Spec.TTL.Duration ||
		s.ObservedExtend != env.Annotations[AnnotationExtend]
}

// ttl brings the TTL bookkeeping in env.Status up to date and returns the time
// left (ok false: no ttl) and, when a warning threshold was just crossed, that
// threshold (the caller emits the Event). It never deletes.
func (r *EnvironmentReconciler) ttl(env *v1.Environment) (left time.Duration, ok bool, warn time.Duration) {
	s := &env.Status
	ext := env.Annotations[AnnotationExtend]
	if env.Spec.TTL == nil {
		s.TTLAnchorTime, s.ExpiryTime, s.ObservedTTL, s.LastWarningThreshold, s.ObservedExtend = nil, nil, nil, nil, ext
		meta.RemoveStatusCondition(&s.Conditions, CondExpired)
		return 0, false, 0
	}
	now := r.now()
	if ttlStale(env) {
		// Seconds: that is all the API stores, so the anchor round-trips exactly.
		s.TTLAnchorTime = &metav1.Time{Time: now.Truncate(time.Second)}
		s.ObservedTTL = &metav1.Duration{Duration: env.Spec.TTL.Duration}
		s.ObservedExtend, s.LastWarningThreshold = ext, nil
	}
	exp := s.TTLAnchorTime.Add(env.Spec.TTL.Duration)
	s.ExpiryTime = &metav1.Time{Time: exp}
	left = exp.Sub(now)
	if left > 0 {
		if c := meta.FindStatusCondition(s.Conditions, CondExpired); c != nil && c.Status == metav1.ConditionTrue {
			setCond(env, CondExpired, metav1.ConditionFalse, ReasonNotExpired, "the ttl was extended")
		}
		for _, w := range expiryWarnings { // ends on the smallest threshold crossed
			if w < env.Spec.TTL.Duration && left <= w && (s.LastWarningThreshold == nil || s.LastWarningThreshold.Duration > w) {
				warn = w
			}
		}
		if warn > 0 {
			s.LastWarningThreshold = &metav1.Duration{Duration: warn}
		}
	}
	return left, true, warn
}

// nextWake is how long to sleep: until the next warning or the expiry, at most one resync.
func nextWake(left time.Duration) time.Duration {
	next := left
	for _, w := range expiryWarnings {
		if left > w {
			next = min(next, left-w)
		}
	}
	return min(next, defaultReadyPoll)
}

const pinnedMsg = "ttl elapsed; kept because of annotation " + AnnotationPinned

// pendingEvent is an Event held back until the status it describes is stored.
type pendingEvent struct{ typ, reason, msg string }

// pin records Expired=True/Pinned and reports whether that is new.
func (r *EnvironmentReconciler) pin(env *v1.Environment) (first bool) {
	c := meta.FindStatusCondition(env.Status.Conditions, CondExpired)
	setCond(env, CondExpired, metav1.ConditionTrue, ReasonPinned, pinnedMsg)
	return c == nil || c.Reason != ReasonPinned
}

// expire deletes an Environment whose ttl has elapsed. A cached object may be
// stale, so it re-reads the Environment and rechecks against the fresh anchor
// (an extend that landed wins), then deletes with the fresh resourceVersion as
// a precondition so an update that lands after the recheck aborts the delete.
func (r *EnvironmentReconciler) expire(ctx context.Context, env *v1.Environment) (ctrl.Result, error) {
	var fresh v1.Environment
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(env), &fresh); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		failed("ExpireGet")
		return ctrl.Result{}, fmt.Errorf("get environment: %w", err)
	}
	if !fresh.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	if fresh.Spec.TTL == nil || pinned(&fresh) || ttlStale(&fresh) || r.now().Before(fresh.Status.TTLAnchorTime.Add(fresh.Spec.TTL.Duration)) {
		return ctrl.Result{RequeueAfter: time.Second}, nil // changed under us: evaluate again
	}
	orig := fresh.DeepCopy()
	setCond(&fresh, CondExpired, metav1.ConditionTrue, ReasonExpired, "ttl elapsed; deleting the environment")
	if err := r.Status().Patch(ctx, &fresh, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); err != nil {
		if apierrors.IsConflict(err) {
			failed("ExpireConflict")
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		failed("StatusPatch")
		return ctrl.Result{}, fmt.Errorf("patch status: %w", err)
	}
	err := r.Delete(ctx, &fresh, client.Preconditions{UID: &fresh.UID, ResourceVersion: &fresh.ResourceVersion})
	switch {
	case apierrors.IsNotFound(err):
		return ctrl.Result{}, nil
	case apierrors.IsConflict(err):
		failed("ExpireConflict")
		return ctrl.Result{RequeueAfter: time.Second}, nil
	case err != nil:
		failed("ExpireDelete")
		return ctrl.Result{}, fmt.Errorf("delete expired environment: %w", err)
	}
	r.event(&fresh, corev1.EventTypeNormal, ReasonExpired, "ttl elapsed; environment deleted")
	return ctrl.Result{}, nil
}

// quickRetry: with less than this left to live, a failing reconcile is retried
// every minute instead of on the (up to ~17m) error backoff, so expiry is not delayed.
const quickRetry = 20 * time.Minute

// withWake makes sure an Environment with a ttl is looked at again at its next
// warning or expiry. A terminal error is already on the conditions and would
// otherwise stop all requeues, so it becomes a plain requeue; so does any
// error close to expiry (the condition and metric were recorded where it arose).
func withWake(res ctrl.Result, err error, left time.Duration) (ctrl.Result, error) {
	wake := nextWake(left)
	switch {
	case err != nil && isTerminalErr(err):
		return ctrl.Result{RequeueAfter: wake}, nil
	case err != nil && left < quickRetry:
		return ctrl.Result{RequeueAfter: min(wake, time.Minute)}, nil
	case err == nil && (res.RequeueAfter == 0 || wake < res.RequeueAfter):
		res.RequeueAfter = wake
	}
	return res, err
}

func isTerminalErr(err error) bool { return errors.Is(err, reconcile.TerminalError(nil)) }
