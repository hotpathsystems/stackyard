package controller

import (
	"context"
	"fmt"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

const (
	// DefaultMaxEnvironments is the default for --max-environments.
	DefaultMaxEnvironments = 400
	capacityRetry          = time.Minute
)

// olderThan orders Environments by creationTimestamp, then UID.
func olderThan(a, b *v1.Environment) bool {
	if c := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); c != 0 {
		return c < 0
	}
	return a.UID < b.UID
}

func classNameFor(env *v1.Environment, d v1.SystemDependency) string {
	if n := env.Spec.Dependencies[d.Name].ClassName; n != "" {
		return n
	}
	return d.DefaultClass
}

// holds reports whether env already occupies capacity: it has started
// provisioning. Admission is sticky, so a cap is never applied to such an env.
// status.dependencies is recorded before the first provider call, so an
// environment that has created a database but no namespace yet holds too.
func holds(env *v1.Environment) bool {
	s := &env.Status
	return s.Namespace != "" || s.DesiredRevision != "" || s.AppliedRevision != "" || len(s.Dependencies) > 0
}

// queuedAhead reports whether e, older than the one being admitted, is in the
// queue ahead of it: never looked at yet, or refused for capacity. One that
// stopped for another reason (missing System, bad ref) is not holding a place.
func queuedAhead(e *v1.Environment) bool {
	c := meta.FindStatusCondition(e.Status.Conditions, CondReady)
	return c == nil || c.Reason == v1.ReasonCapacityExceeded
}

// capacity returns "" if env is admitted, else the reason it is not. Counted
// against a cap are the Environments (not being deleted) that hold capacity
// (pinned ones too: they keep their resources) plus the older ones waiting in
// the queue; for a class's maxEnvironments only those using the class. env is
// admitted while that count is below the cap, and always once it holds
// capacity itself, so lowering a cap never evicts. Best effort: the cached
// List can lag, so concurrent admissions may briefly overshoot.
func (r *EnvironmentReconciler) capacity(ctx context.Context, env *v1.Environment, sys *v1.System, classes map[string]v1.DependencyClass) (string, error) {
	if holds(env) {
		return "", nil
	}
	var list v1.EnvironmentList
	if err := r.List(ctx, &list); err != nil {
		return "", fmt.Errorf("list environments: %w", err)
	}
	var counted []*v1.Environment
	for i := range list.Items {
		e := &list.Items[i]
		if e.UID != env.UID && e.DeletionTimestamp.IsZero() && (holds(e) || olderThan(e, env) && queuedAhead(e)) {
			counted = append(counted, e)
		}
	}
	limit := r.MaxEnvironments
	if limit < 1 {
		limit = DefaultMaxEnvironments
	}
	if len(counted) >= limit {
		return fmt.Sprintf("the cluster is at its limit of %d environments", limit), nil
	}

	systems := map[types.NamespacedName]*v1.System{client.ObjectKeyFromObject(sys): sys}
	for _, d := range sys.Spec.Dependencies {
		name := classNameFor(env, d)
		limitN := classes[name].Spec.MaxEnvironments // a missing class has no cap
		if limitN == nil {
			continue
		}
		used := 0
		for _, e := range counted {
			key := types.NamespacedName{Namespace: e.Namespace, Name: e.Spec.SystemName}
			s, ok := systems[key]
			if !ok {
				s = &v1.System{}
				switch err := r.Get(ctx, key, s); {
				case apierrors.IsNotFound(err):
					s = nil // no System: it cannot be using a class
				case err != nil:
					return "", fmt.Errorf("get system %s: %w", key, err)
				}
				systems[key] = s
			}
			if s != nil && slices.ContainsFunc(s.Spec.Dependencies, func(sd v1.SystemDependency) bool { return classNameFor(e, sd) == name }) {
				used++
			}
		}
		if used >= int(*limitN) {
			return fmt.Sprintf("DependencyClass %q is at its limit of %d environments", name, *limitN), nil
		}
	}
	return "", nil
}
