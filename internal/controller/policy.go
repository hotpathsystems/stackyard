package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/Jacobbrewer1/stackyard/api/v1alpha1"
	"github.com/Jacobbrewer1/stackyard/internal/apply"
)

// errPolicyConflict means the policies matching a System name different ceilings.
var errPolicyConflict = errors.New("policy conflict")

// policyDecision is what the ChartPolicies matching a System allow.
type policyDecision struct {
	Kinds   []string // union of allowKinds, sorted
	Ceiling string   // "" when no matching policy names one
}

// decide merges the policies that select the System ns/name: allowed kinds are
// unioned; ceilings are never merged, so two different ones are a conflict.
func decide(ns, name string, policies []v1.ChartPolicy) (policyDecision, error) {
	var (
		d        policyDecision
		ceilings = map[string][]string{} // ceiling -> policies naming it
	)
	for _, p := range policies {
		s := p.Spec.Selector
		if !slices.Contains(s.Namespaces, ns) || len(s.Systems) > 0 && !slices.Contains(s.Systems, name) {
			continue
		}
		for _, k := range p.Spec.AllowKinds {
			d.Kinds = append(d.Kinds, string(k))
		}
		// A ServiceAccount-only policy needs no ceiling (the CRD refuses one); ignore it defensively.
		if c := p.Spec.CeilingClusterRole; c != "" && slices.ContainsFunc(p.Spec.AllowKinds, func(k v1.ChartKind) bool { return k != v1.ChartKindServiceAccount }) {
			ceilings[c] = append(ceilings[c], p.Name)
		}
	}
	slices.Sort(d.Kinds)
	d.Kinds = slices.Compact(d.Kinds)
	if len(ceilings) > 1 {
		var parts []string
		for c, ps := range ceilings {
			slices.Sort(ps)
			parts = append(parts, fmt.Sprintf("%s (%s)", c, strings.Join(ps, ", ")))
		}
		slices.Sort(parts)
		return policyDecision{}, fmt.Errorf("%w: ChartPolicies matching System %s/%s name different ceilings, which are never merged: %s", errPolicyConflict, ns, name, strings.Join(parts, "; "))
	}
	for c := range ceilings {
		d.Ceiling = c
	}
	return d, nil
}

// policyFor reads the ChartPolicies and decides for the System. ChartPolicies
// are few, so they are filtered here rather than indexed.
func (r *EnvironmentReconciler) policyFor(ctx context.Context, sys *v1.System) (policyDecision, error) {
	var list v1.ChartPolicyList
	if err := r.List(ctx, &list); err != nil {
		return policyDecision{}, fmt.Errorf("list ChartPolicies: %w", err)
	}
	return decide(sys.Namespace, sys.Name, list.Items)
}

// ceilingProblem says why role cannot serve as a ceiling, or "" if it can. A
// ceiling is held by the apply identity, so it must be a plain, bounded role.
func ceilingProblem(role *rbacv1.ClusterRole) string {
	if role.Labels[v1.LabelCeiling] != "true" {
		return fmt.Sprintf("it does not carry the label %s=true", v1.LabelCeiling)
	}
	if role.AggregationRule != nil {
		return "it has an aggregationRule"
	}
	for _, r := range role.Rules {
		for _, list := range [][]string{r.APIGroups, r.Resources, r.Verbs} {
			if slices.Contains(list, "*") {
				return "it uses a wildcard (*)"
			}
		}
		for _, v := range []string{"escalate", "bind", "impersonate"} {
			if slices.Contains(r.Verbs, v) {
				return "it grants the " + v + " verb"
			}
		}
		if len(r.NonResourceURLs) > 0 {
			return "it grants nonResourceURLs"
		}
	}
	return ""
}

// failClosed removes the environment's grants: the policy cannot be trusted right now.
func (r *EnvironmentReconciler) failClosed(ctx context.Context, env *v1.Environment) error {
	ns := env.Status.Namespace
	if ns == "" {
		return nil
	}
	if ok, err := r.namespaceUsable(ctx, ns); !ok || err != nil {
		return err
	}
	if err := r.Applier.EnsureGrants(ctx, env, ns, apply.Grants{}); err != nil {
		failed("GrantsFailed")
		r.log().Error("revoke ChartPolicy grants", "environment", env.Name, "err", err)
		return fmt.Errorf("revoke grants: %w", err)
	}
	return nil
}

// namespaceUsable reports whether the workload namespace exists and is not terminating.
func (r *EnvironmentReconciler) namespaceUsable(ctx context.Context, name string) (bool, error) {
	var ns corev1.Namespace
	switch err := r.APIReader.Get(ctx, types.NamespacedName{Name: name}, &ns); {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		failed("NamespaceGet")
		return false, fmt.Errorf("get namespace: %w", err)
	}
	return ns.DeletionTimestamp.IsZero(), nil
}

// checkPolicy decides for the System. A non-nil result means the reconcile
// must stop and return it with the error; the condition is already set. Every
// stop revokes the environment's grants first: a policy that cannot be
// trusted grants nothing.
func (r *EnvironmentReconciler) checkPolicy(ctx context.Context, env *v1.Environment, sys *v1.System) (policyDecision, *reconcile.Result, error) {
	d, err := r.policyFor(ctx, sys)
	halt := func(reason, msg, metric string, res reconcile.Result) (policyDecision, *reconcile.Result, error) {
		stop(env, CondResolved, metav1.ConditionFalse, reason, msg)
		failed(metric)
		return d, &res, r.failClosed(ctx, env)
	}
	switch {
	case errors.Is(err, errPolicyConflict):
		// Steady state until an admin edits a policy, which wakes us (the ChartPolicy watch).
		return halt(v1.ReasonPolicyConflict, err.Error(), "PolicyConflict", reconcile.Result{})
	case err != nil:
		stop(env, CondResolved, metav1.ConditionFalse, ReasonResolveFailed, "reading ChartPolicies failed (details in the manager log)")
		failed("PolicyList")
		return d, &reconcile.Result{}, err
	case d.Ceiling == "":
		return d, nil, nil
	}
	var role rbacv1.ClusterRole
	switch err := r.APIReader.Get(ctx, types.NamespacedName{Name: d.Ceiling}, &role); {
	case apierrors.IsNotFound(err):
		// The ClusterRole watch wakes us; the poll is a backstop.
		return halt(ReasonPolicyCeilingMissing, fmt.Sprintf("ceiling ClusterRole %q named by a ChartPolicy for this System does not exist", d.Ceiling), "PolicyCeilingMissing", reconcile.Result{RequeueAfter: systemRetry})
	case err != nil:
		stop(env, CondResolved, metav1.ConditionFalse, ReasonResolveFailed, "reading the ceiling ClusterRole failed (details in the manager log)")
		failed("CeilingGet")
		return d, &reconcile.Result{}, fmt.Errorf("get ceiling ClusterRole: %w", err)
	}
	if why := ceilingProblem(&role); why != "" {
		return halt(ReasonPolicyCeilingInvalid, fmt.Sprintf("ceiling ClusterRole %q cannot be used: %s", d.Ceiling, why), "PolicyCeilingInvalid", reconcile.Result{RequeueAfter: systemRetry})
	}
	return d, nil, nil
}

// grants is what the apply identity gets under d.
func (d policyDecision) grants() apply.Grants { return apply.GrantsFor(d.Kinds, d.Ceiling) }

// envsForCeiling wakes the Environments of every System whose policy names the ClusterRole.
func (r *EnvironmentReconciler) envsForCeiling(ctx context.Context, o client.Object) []reconcile.Request {
	var list v1.ChartPolicyList
	if err := r.List(ctx, &list); err != nil {
		failed("CeilingWatchList")
		r.log().Error("list ChartPolicies for ceiling", "ceiling", o.GetName(), "err", err)
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		if list.Items[i].Spec.CeilingClusterRole == o.GetName() {
			reqs = append(reqs, r.envsForPolicy(ctx, &list.Items[i])...)
		}
	}
	return reqs
}

// envsForPolicy wakes the Environments of every System the policy selects.
func (r *EnvironmentReconciler) envsForPolicy(ctx context.Context, o client.Object) []reconcile.Request {
	p, ok := o.(*v1.ChartPolicy)
	if !ok {
		return nil
	}
	var reqs []reconcile.Request
	for _, ns := range p.Spec.Selector.Namespaces {
		var list v1.EnvironmentList
		if err := r.List(ctx, &list, client.InNamespace(ns)); err != nil {
			// The wake-up is lost, not the work: Environments resync on their own.
			failed("PolicyWatchList")
			r.log().Error("list environments for policy", "policy", p.Name, "namespace", ns, "err", err)
			continue
		}
		sys := p.Spec.Selector.Systems
		reqs = append(reqs, requestsFor(list.Items, func(e *v1.Environment) bool {
			return len(sys) == 0 || slices.Contains(sys, e.Spec.SystemName)
		})...)
	}
	return reqs
}
