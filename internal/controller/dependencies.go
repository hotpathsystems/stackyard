package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/deps"
)

// The manager has no Secret access and no access to CNPG objects of its own
// (both are granted per namespace by the cluster admin: config/rbac/examples).
// Binding Secrets are written as the environment's ServiceAccount. All it keeps
// here is the read of the CRDs it needs to tell "operator missing" apart.
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get,resourceNames=clusters.postgresql.cnpg.io;databases.postgresql.cnpg.io;databaseroles.postgresql.cnpg.io

const (
	// CondDeprovisioned reports teardown of dependencies on a deleting Environment.
	CondDeprovisioned = "Deprovisioned"
	// DefaultDependencyTimeout is how long teardown may wait on a dependency before it is reported stuck.
	DefaultDependencyTimeout = 5 * time.Minute

	// rbacGrace is how long after namespace creation a Forbidden from the
	// impersonated client is blamed on RBAC propagation rather than a real denial.
	rbacGrace = 30 * time.Second
	// rbacRetry is the wait before trying again.
	rbacRetry = 2 * time.Second
	// provisionPoll is the wait while a dependency is being created.
	provisionPoll = 5 * time.Second
	// depRetry is the wait after a dependency fault that a person has to fix.
	depRetry = 30 * time.Second
)

// target identifies what a class points at, so that a class edited to point
// elsewhere is a different provisioned dependency.
func target(s v1.DependencyClassSpec) string {
	switch {
	case s.Postgres != nil && s.Postgres.Connection != nil:
		return "postgres-direct/" + s.Postgres.Connection.SecretNamespace + "/" + s.Postgres.Connection.SecretName
	case s.Postgres != nil:
		return "postgres/" + s.Postgres.ClusterNamespace + "/" + s.Postgres.ClusterName
	case s.External != nil:
		return "external/" + s.External.SecretNamespace + "/" + s.External.SecretName
	}
	return string(s.Type)
}

// legacyNames reports whether the dependency is recorded without scoped names
// (by an earlier release). Such a dependency keeps them, including when its
// class is renamed on the same target; any other dependency is scoped.
func legacyNames(env *v1.Environment, name string, class v1.DependencyClassSpec) bool {
	return slices.ContainsFunc(env.Status.Dependencies, func(o v1.ProvisionedDependency) bool {
		return o.Name == name && target(o.Class) == target(class) && !o.ScopedNames
	})
}

func sameDependency(a, b v1.ProvisionedDependency) bool {
	return a.Name == b.Name && a.ClassName == b.ClassName && target(a.Class) == target(b.Class)
}

// provision runs every dependency's provider and sets DependenciesReady. It
// returns the binding Secret data by Secret name and the egress the
// environment namespace needs. A non-nil result means the reconcile must stop
// and return it with the error. It runs on every reconcile, so a dependency
// that goes away is noticed.
func (r *EnvironmentReconciler) provision(ctx context.Context, env, orig *v1.Environment, rdeps []v1.RevisionDependency, classes map[string]v1.DependencyClass) (
	map[string]map[string][]byte, []networkingv1.NetworkPolicyEgressRule, *ctrl.Result, error) {
	var want []v1.ProvisionedDependency
	for _, d := range rdeps {
		want = append(want, v1.ProvisionedDependency{Name: d.Name, ClassName: d.ClassName, Class: classes[d.ClassName].Spec,
			ScopedNames: !legacyNames(env, d.Name, classes[d.ClassName].Spec)})
	}
	if len(want) == 0 && len(env.Status.Dependencies) == 0 {
		setCond(env, CondDependenciesReady, metav1.ConditionTrue, ReasonNoDependencies, "the System declares no dependencies")
		return nil, nil, nil, nil
	}
	defer phase("dependencies")()

	if res, err := r.pruneDependencies(ctx, env, orig, want); res != nil {
		return nil, nil, res, err
	}
	if len(want) == 0 {
		setCond(env, CondDependenciesReady, metav1.ConditionTrue, ReasonNoDependencies, "the System declares no dependencies")
		return nil, nil, nil, nil
	}
	if err := r.record(ctx, env, orig, want); err != nil {
		failed("DependencyRecord")
		stop(env, CondDependenciesReady, metav1.ConditionFalse, v1.ReasonDependencyFailed, recordFailure(err))
		r.log().Error("record dependencies", "environment", env.Name, "err", err)
		return nil, nil, &ctrl.Result{}, fmt.Errorf("record dependencies: %w", err)
	}

	var (
		data    = map[string]map[string][]byte{}
		egress  []networkingv1.NetworkPolicyEgressRule
		waiting []string
		notices []string
	)
	for _, d := range rdeps {
		class := classes[d.ClassName]
		fail := func(err error) (map[string]map[string][]byte, []networkingv1.NetworkPolicyEgressRule, *ctrl.Result, error) {
			res, rerr := r.depFailure(env, d.Name, err)
			return nil, nil, &res, rerr
		}
		p, ok := r.Providers[class.Spec.Type]
		if !ok {
			return fail(deps.Errorf(v1.ReasonDependencyFailed, "no provider for class type %q", class.Spec.Type))
		}
		egress = append(egress, p.Egress(class)...)
		if err := p.Preflight(ctx, class); err != nil {
			return fail(err)
		}
		rq := deps.Request{Env: env, Dep: d, Class: class, LegacyNames: legacyNames(env, d.Name, class.Spec)}
		b, err := p.Provision(ctx, rq)
		var pending *deps.PendingError
		switch {
		case errors.As(err, &pending):
			waiting = append(waiting, d.Name+": "+pending.Message)
		case err != nil:
			return fail(err)
		default:
			data[d.BindingSecretName] = b
			if n, ok := p.(deps.Noter); ok {
				if msg := n.Notice(rq); msg != "" && !slices.Contains(notices, msg) {
					notices = append(notices, msg)
				}
			}
		}
	}
	if len(waiting) > 0 {
		stop(env, CondDependenciesReady, metav1.ConditionFalse, v1.ReasonDependencyProvisioning, "waiting for "+strings.Join(waiting, "; "))
		failed(v1.ReasonDependencyProvisioning)
		return nil, nil, &ctrl.Result{RequeueAfter: provisionPoll}, nil
	}
	msg := "all dependencies are provisioned and bound"
	if len(notices) > 0 {
		msg += ". Note: " + strings.Join(notices, ". ")
	}
	setCond(env, CondDependenciesReady, metav1.ConditionTrue, ReasonProvisioned, msg)
	return data, egress, nil, nil
}

// pruneDependencies deprovisions what status records but the System (or the
// environment's class choice) no longer asks for (unless a wanted dependency
// shares its target), then forgets it and deletes
// the binding Secret of a dependency that is gone altogether. A non-nil result
// means the reconcile must stop.
func (r *EnvironmentReconciler) pruneDependencies(ctx context.Context, env, orig *v1.Environment, want []v1.ProvisionedDependency) (*ctrl.Result, error) {
	for _, rec := range slices.Clone(env.Status.Dependencies) {
		if slices.ContainsFunc(want, func(w v1.ProvisionedDependency) bool { return sameDependency(w, rec) }) {
			continue
		}
		p, ok := r.Providers[rec.Class.Type]
		if !ok {
			res, err := r.depFailure(env, rec.Name, deps.Errorf(v1.ReasonDependencyFailed, "no provider for class type %q to remove the old dependency", rec.Class.Type))
			return &res, err
		}
		// A dependency with the same name on the same target (a class change)
		// uses what the provider made for this one, and so do all dependencies
		// recorded without scoped names (one database and role per
		// environment): tearing it down while another wanted dependency uses it
		// would destroy that one's data.
		shared := slices.ContainsFunc(want, func(w v1.ProvisionedDependency) bool {
			return target(w.Class) == target(rec.Class) && (w.Name == rec.Name || !w.ScopedNames && !rec.ScopedNames)
		})
		if !shared {
			err := p.Deprovision(ctx, requestFor(env, rec))
			switch {
			case errors.Is(err, deps.ErrPending):
				stop(env, CondDependenciesReady, metav1.ConditionFalse, v1.ReasonDependencyProvisioning, fmt.Sprintf("removing dependency %q (class %s): %v", rec.Name, rec.ClassName, err))
				failed(v1.ReasonDependencyProvisioning)
				return &ctrl.Result{RequeueAfter: provisionPoll}, nil
			case err != nil:
				res, rerr := r.depFailure(env, rec.Name, err)
				return &res, rerr
			}
		}
		keep := slices.DeleteFunc(slices.Clone(env.Status.Dependencies), func(o v1.ProvisionedDependency) bool { return sameDependency(o, rec) })
		if err := r.writeDependencies(ctx, env, orig, keep); err != nil {
			failed("DependencyRecord")
			r.log().Error("forget dependency", "environment", env.Name, "dependency", rec.Name, "err", err)
			stop(env, CondDependenciesReady, metav1.ConditionFalse, v1.ReasonDependencyFailed, recordFailure(err))
			return &ctrl.Result{}, fmt.Errorf("forget dependency %q: %w", rec.Name, err)
		}
		if !slices.ContainsFunc(want, func(w v1.ProvisionedDependency) bool { return w.Name == rec.Name }) && env.Status.Namespace != "" {
			if err := r.Applier.DeleteBinding(ctx, env, env.Status.Namespace, rec.Name+"-binding"); err != nil {
				failed("BindingDelete")
				r.log().Error("delete binding Secret", "environment", env.Name, "dependency", rec.Name, "err", err)
				stop(env, CondDependenciesReady, metav1.ConditionFalse, v1.ReasonDependencyFailed, fmt.Sprintf("dependency %q: removing its binding Secret failed (details in the manager log)", rec.Name))
				return &ctrl.Result{}, fmt.Errorf("delete binding %q: %w", rec.Name, err)
			}
		}
	}
	return nil, nil
}

func requestFor(env *v1.Environment, rec v1.ProvisionedDependency) deps.Request {
	return deps.Request{
		Env:         env,
		Dep:         v1.RevisionDependency{Name: rec.Name, ClassName: rec.ClassName, BindingSecretName: rec.Name + "-binding"},
		Class:       v1.DependencyClass{ObjectMeta: metav1.ObjectMeta{Name: rec.ClassName}, Spec: rec.Class},
		LegacyNames: !rec.ScopedNames,
	}
}

// depFailure turns a provider error into DependenciesReady=False. Provider
// errors carry their own reason and are safe to show; anything else is logged
// and replaced by generic text. Faults only a person can fix are polled
// slowly instead of retried hot, and are not terminal: the operator or class
// may appear later.
func (r *EnvironmentReconciler) depFailure(env *v1.Environment, dep string, err error) (ctrl.Result, error) {
	var de *deps.Error
	if !errors.As(err, &de) {
		r.log().Error("dependency failed", "environment", env.Name, "dependency", dep, "err", err)
		failed(v1.ReasonDependencyFailed)
		stop(env, CondDependenciesReady, metav1.ConditionFalse, v1.ReasonDependencyFailed, fmt.Sprintf("dependency %q: provisioning failed (details in the manager log)", dep))
		return ctrl.Result{}, fmt.Errorf("provision %q: %w", dep, err)
	}
	r.log().Warn("dependency not ready", "environment", env.Name, "dependency", dep, "reason", de.Reason, "err", err)
	failed(de.Reason)
	stop(env, CondDependenciesReady, metav1.ConditionFalse, de.Reason, fmt.Sprintf("dependency %q: %v", dep, err))
	return ctrl.Result{RequeueAfter: depRetry}, nil
}

// rbacPropagating reports whether err is the Forbidden a fresh namespace's
// RoleBinding causes until the API server's authorizer has seen it, and if so
// sets Deployed=False/RBACPropagating and the short retry to return. The
// original message stays in the condition and the log: a real denial that
// happens to fall inside the grace period must not be hidden.
func (r *EnvironmentReconciler) rbacPropagating(ctx context.Context, env *v1.Environment, ns string, err error) (ctrl.Result, bool) {
	if !apierrors.IsForbidden(err) {
		return ctrl.Result{}, false
	}
	var n corev1.Namespace
	if gerr := r.APIReader.Get(ctx, types.NamespacedName{Name: ns}, &n); gerr != nil || r.now().Sub(n.CreationTimestamp.Time) > rbacGrace {
		return ctrl.Result{}, false
	}
	r.log().Warn("forbidden right after namespace creation, retrying", "environment", env.Name, "namespace", ns, "err", err)
	stop(env, CondDeployed, metav1.ConditionFalse, ReasonRBACPropagating, "waiting for the new namespace's RBAC to take effect: "+err.Error())
	failed("RBACPropagating")
	return ctrl.Result{RequeueAfter: rbacRetry}, true
}

// provisioned is the environment's recorded dependencies in a stable order.
func provisioned(env *v1.Environment) []v1.ProvisionedDependency {
	out := slices.Clone(env.Status.Dependencies)
	slices.SortFunc(out, func(a, b v1.ProvisionedDependency) int {
		return strings.Compare(a.Name+"/"+a.ClassName+"/"+target(a.Class), b.Name+"/"+b.ClassName+"/"+target(b.Class))
	})
	return out
}

// record adds to status the dependencies about to be provisioned (with a
// snapshot of their class), ahead of the first provider call, so that a crash
// after the provider created something still leaves teardown knowing exactly
// where to look. The Environment is all that is guaranteed to outlive a deleted
// team namespace (the System and Revisions are deleted with it).
func (r *EnvironmentReconciler) record(ctx context.Context, env, orig *v1.Environment, want []v1.ProvisionedDependency) error {
	all := slices.Clone(env.Status.Dependencies)
	for _, w := range want {
		if !slices.ContainsFunc(all, func(o v1.ProvisionedDependency) bool { return sameDependency(o, w) }) {
			all = append(all, w)
		}
	}
	if len(all) == len(env.Status.Dependencies) {
		return nil
	}
	return r.writeDependencies(ctx, env, orig, all)
}

// errScopedNamesLost is returned when the API server dropped scopedNames from
// what was written: the Environment CRD predates the field.
var errScopedNamesLost = errors.New("Environment CRD is missing status.dependencies[].scopedNames; upgrade the CRD") //nolint:revive,staticcheck // shown to users as a condition message

// recordFailure is the condition message for a failed write of status.dependencies.
func recordFailure(err error) string {
	if errors.Is(err, errScopedNamesLost) {
		return err.Error()
	}
	return "recording dependencies failed (details in the manager log)"
}

// writeDependencies patches status.dependencies immediately. orig is
// advanced so the reconcile's final, optimistically locked status patch does
// not conflict with this one. The result is read back: a scoped record that
// comes back unscoped would read as a legacy one from now on, so the write is
// undone and refused.
func (r *EnvironmentReconciler) writeDependencies(ctx context.Context, env, orig *v1.Environment, list []v1.ProvisionedDependency) error {
	// Patch a copy: the response would overwrite the conditions set so far in env.
	tmp := env.DeepCopy()
	tmp.Status.Dependencies = slices.Clone(list)
	if err := r.Status().Patch(ctx, tmp, client.MergeFrom(env.DeepCopy())); err != nil {
		return err
	}
	if slices.ContainsFunc(list, func(w v1.ProvisionedDependency) bool {
		return w.ScopedNames && !slices.ContainsFunc(tmp.Status.Dependencies, func(o v1.ProvisionedDependency) bool { return sameDependency(o, w) && o.ScopedNames })
	}) {
		undo := tmp.DeepCopy()
		undo.Status.Dependencies = env.Status.Dependencies
		if r.Status().Patch(ctx, undo, client.MergeFrom(tmp)) == nil { // best effort: the error below stops the reconcile
			env.ResourceVersion, orig.ResourceVersion = undo.ResourceVersion, undo.ResourceVersion
		}
		return errScopedNamesLost
	}
	env.Status.Dependencies = list
	env.ResourceVersion, orig.ResourceVersion = tmp.ResourceVersion, tmp.ResourceVersion
	return nil
}

// deprovision tears down every dependency recorded in status, from the
// recorded class snapshot (never from the current class, which may have been
// edited or deleted). It is idempotent and restarts from the top on every
// call, so a crash anywhere resumes cleanly. done is false while something is
// still finishing; teardown that waits longer than the dependency timeout, or
// fails, is reported on the Deprovisioned condition and an Event.
func (r *EnvironmentReconciler) deprovision(ctx context.Context, env *v1.Environment) (done bool, res ctrl.Result, err error) {
	for _, rec := range provisioned(env) {
		p, ok := r.Providers[rec.Class.Type]
		if !ok {
			return false, r.deprovisionStuck(ctx, env, rec, "DeprovisionBlocked", fmt.Sprintf("no provider for class type %q", rec.Class.Type)), nil
		}
		switch err := p.Deprovision(ctx, requestFor(env, rec)); {
		case errors.Is(err, deps.ErrPending):
			if env.DeletionTimestamp != nil && r.now().Sub(env.DeletionTimestamp.Time) > cmp.Or(r.DependencyTimeout, DefaultDependencyTimeout) {
				return false, r.deprovisionStuck(ctx, env, rec, ReasonDependencyStuck, err.Error()), nil
			}
			r.setDeprovisioned(ctx, env, "Deprovisioning", fmt.Sprintf("dependency %q: %v", rec.Name, err))
			return false, ctrl.Result{RequeueAfter: cmp.Or(r.RequeueAfter, defaultPoll)}, nil
		case err != nil:
			failed("Deprovision")
			r.log().Error("deprovision failed", "environment", env.Name, "dependency", rec.Name, "err", err)
			reason, msg := ReasonDeprovisionFailed, fmt.Sprintf("dependency %q: deprovisioning failed (details in the manager log)", rec.Name)
			var de *deps.Error
			if errors.As(err, &de) {
				reason, msg = de.Reason, fmt.Sprintf("dependency %q: %v", rec.Name, err)
			}
			r.setDeprovisioned(ctx, env, reason, msg)
			r.event(env, corev1.EventTypeWarning, ReasonDeprovisionFailed, msg)
			return false, ctrl.Result{}, fmt.Errorf("deprovision %q: %w", rec.Name, err)
		}
	}
	return true, ctrl.Result{}, nil
}

// deprovisionStuck records a dependency that cannot be torn down (no
// provider, or waiting past the timeout) as Deprovisioned=False, an Event
// and a metric, and returns the slow retry. The environment stays in
// teardown until the dependency is fixed or the environment is orphaned.
func (r *EnvironmentReconciler) deprovisionStuck(ctx context.Context, env *v1.Environment, rec v1.ProvisionedDependency, reason, why string) ctrl.Result {
	failed(reason)
	msg := fmt.Sprintf("dependency %q (class %s): %s; fix it, or annotate the Environment %s=true to leave the dependency in place", rec.Name, rec.ClassName, why, AnnotationOrphan)
	r.setDeprovisioned(ctx, env, reason, msg)
	r.event(env, corev1.EventTypeWarning, reason, msg)
	return ctrl.Result{RequeueAfter: systemRetry}
}

// setDeprovisioned records the Deprovisioned condition on a deleting
// Environment. It is best effort: a lost write is retried by the next pass.
func (r *EnvironmentReconciler) setDeprovisioned(ctx context.Context, env *v1.Environment, reason, msg string) {
	orig := env.DeepCopy()
	setCond(env, CondDeprovisioned, metav1.ConditionFalse, reason, msg)
	if equality.Semantic.DeepEqual(orig.Status, env.Status) {
		return
	}
	if err := r.Status().Patch(ctx, env, client.MergeFrom(orig)); err != nil {
		failed("StatusPatch")
		r.log().Warn("record Deprovisioned condition", "environment", env.Name, "err", err)
	}
}

// existingDependencies lists, for the Event of an orphaned environment, what
// really exists for each recorded dependency (not what might).
func (r *EnvironmentReconciler) existingDependencies(ctx context.Context, env *v1.Environment) []string {
	var out []string
	for _, rec := range provisioned(env) {
		p, ok := r.Providers[rec.Class.Type]
		if !ok {
			out = append(out, fmt.Sprintf("dependency %s (class %s): not checked, no provider", rec.Name, rec.ClassName))
			continue
		}
		found, err := p.Existing(ctx, requestFor(env, rec))
		if err != nil {
			r.log().Warn("listing orphaned dependency objects", "environment", env.Name, "dependency", rec.Name, "err", err)
			out = append(out, fmt.Sprintf("dependency %s (class %s): not checked (see the manager log)", rec.Name, rec.ClassName))
		}
		for _, f := range found {
			out = append(out, fmt.Sprintf("dependency %s (class %s): %s", rec.Name, rec.ClassName, f))
		}
	}
	return out
}
