package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/apply"
	"github.com/hotpathsystems/stackyard/internal/render"
)

// errPolicyConflict means the policies matching a System name different ceilings.
var errPolicyConflict = errors.New("policy conflict")

// errPolicyRuleInvalid means a custom kind of a matching policy has a rule or ready expression that does not compile, or a key that is not group/version/Kind of a custom group.
var errPolicyRuleInvalid = errors.New("policy rule invalid")

// customKind is one allowed custom kind: its compiled rules and ready check,
// and the source spec the policy fingerprint is taken from.
type customKind struct {
	Key    string // "group/version/Kind"
	GVK    schema.GroupVersionKind
	Spec   v1.CustomKind
	Render render.CustomKind
	Ready  *render.ReadyCheck
}

// policyDecision is what the ChartPolicies matching a System allow.
type policyDecision struct {
	Kinds    []v1.ChartKind // union of allowKinds, sorted
	Custom   []customKind   // union of customKinds, sorted by key
	Ceiling  string         // "" when no matching policy names one
	Bindable []string       // union of bindableClusterRoles, sorted
	// PodSecurity is the namespace's Pod Security Standard: baseline when any
	// matching policy asks for it, otherwise restricted.
	PodSecurity v1.PodSecurityLevel
}

// fingerprint identifies the custom kinds' rules and ready checks; "" when there are none.
func (d policyDecision) fingerprint() string {
	if len(d.Custom) == 0 {
		return ""
	}
	specs := make([]v1.CustomKind, len(d.Custom))
	for i, c := range d.Custom {
		specs[i] = c.Spec
	}
	b, _ := json.Marshal(specs) // plain strings: cannot fail
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// customGroupKinds are the group and Kind of the custom kinds (versions do not matter).
func (d policyDecision) customGroupKinds() []schema.GroupKind {
	gks := make([]schema.GroupKind, len(d.Custom))
	for i, c := range d.Custom {
		gks[i] = c.GVK.GroupKind()
	}
	return gks
}

// decide merges the policies that select the System ns/name: allowed kinds are
// unioned; ceilings are never merged, so two different ones are a conflict.
func decide(ns, name string, policies []v1.ChartPolicy) (policyDecision, error) {
	var (
		d        policyDecision
		ceilings = map[string][]string{}         // ceiling -> policies naming it
		customBy = map[schema.GroupKind]string{} // custom kind -> the policy that allows it
	)
	for _, p := range policies {
		s := p.Spec.Selector
		if !slices.Contains(s.Namespaces, ns) || len(s.Systems) > 0 && !slices.Contains(s.Systems, name) {
			continue
		}
		d.Kinds = append(d.Kinds, p.Spec.AllowKinds...)
		d.Bindable = append(d.Bindable, p.Spec.BindableClusterRoles...)
		if p.Spec.PodSecurity == v1.PodSecurityBaseline {
			d.PodSecurity = v1.PodSecurityBaseline
		}
		for _, k := range p.Spec.CustomKinds {
			gvk, ok := v1.ParseCustomKind(k.Kind)
			if !ok {
				return policyDecision{}, fmt.Errorf("%w: ChartPolicy %s, custom kind %s: want group/version/Kind of a custom group", errPolicyRuleInvalid, p.Name, k.Kind)
			}
			gk := gvk.GroupKind()
			if other, dup := customBy[gk]; dup {
				first, second := min(other, p.Name), max(other, p.Name)
				return policyDecision{}, fmt.Errorf("%w: ChartPolicies %s and %s both allow custom kind %s/%s for System %s/%s", errPolicyConflict, first, second, gk.Group, gk.Kind, ns, name)
			}
			ck := customKind{Key: k.Kind, GVK: gvk, Spec: k}
			var err error
			if ck.Render, err = render.CompileCustomKind(k); err == nil {
				ck.Ready, err = render.CompileReady(k.Ready)
			}
			if err != nil {
				return policyDecision{}, fmt.Errorf("%w: ChartPolicy %s, custom kind %s: %v", errPolicyRuleInvalid, p.Name, k.Kind, err) //nolint:errorlint // only errPolicyRuleInvalid may classify this; the CEL error is text
			}
			customBy[gk] = p.Name
			d.Custom = append(d.Custom, ck)
		}
		// A ServiceAccount-only policy needs no ceiling (the CRD refuses one); ignore it defensively.
		if c := p.Spec.CeilingClusterRole; c != "" && (len(p.Spec.CustomKinds) > 0 || slices.ContainsFunc(p.Spec.AllowKinds, func(k v1.ChartKind) bool { return k != v1.ChartKindServiceAccount })) {
			ceilings[c] = append(ceilings[c], p.Name)
		}
	}
	slices.SortFunc(d.Custom, func(a, b customKind) int { return strings.Compare(a.Key, b.Key) })
	slices.Sort(d.Kinds)
	d.Kinds = slices.Compact(d.Kinds)
	slices.Sort(d.Bindable)
	d.Bindable = slices.Compact(d.Bindable)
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
	if d.PodSecurity == "" {
		d.PodSecurity = v1.PodSecurityRestricted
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
	if !strings.HasPrefix(role.Name, v1.CeilingPrefix) { // the CRD enforces this on the policy; do not rely on it
		return "its name does not start with " + v1.CeilingPrefix
	}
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
	usable, err := r.namespaceUsable(ctx, ns)
	if err != nil {
		return err
	}
	if !usable {
		// The namespaced bindings go with the namespace; the cluster-scoped ones do not.
		if err := r.Applier.RevokeClusterGrants(ctx, env, ns); err != nil {
			failed("GrantsFailed")
			r.log().Error("revoke cluster-scoped ChartPolicy grants", "environment", env.Name, "namespace", ns, "err", err)
			return fmt.Errorf("revoke cluster grants: %w", err)
		}
		return nil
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
	// halt stops the reconcile with Resolved=False and revokes the grants; cause,
	// if any, is returned too so that the reconcile is retried.
	halt := func(reason, msg, metric string, res reconcile.Result, cause error) (policyDecision, *reconcile.Result, error) {
		stop(env, CondResolved, metav1.ConditionFalse, reason, msg)
		failed(metric)
		return d, &res, errors.Join(cause, r.failClosed(ctx, env))
	}
	switch {
	case errors.Is(err, errPolicyRuleInvalid):
		// Steady state until an admin fixes the policy, which wakes us (the ChartPolicy watch).
		return halt(ReasonPolicyRuleInvalid, err.Error(), "PolicyRuleInvalid", reconcile.Result{}, nil)
	case errors.Is(err, errPolicyConflict):
		// Steady state until an admin edits a policy, which wakes us (the ChartPolicy watch).
		return halt(v1.ReasonPolicyConflict, err.Error(), "PolicyConflict", reconcile.Result{}, nil)
	case err != nil:
		r.log().Error("read ChartPolicies", "environment", env.Name, "err", err)
		return halt(ReasonResolveFailed, "reading ChartPolicies failed (details in the manager log)", "PolicyList", reconcile.Result{}, err)
	case d.Ceiling == "":
		return d, nil, nil
	}
	var role rbacv1.ClusterRole
	switch err := r.APIReader.Get(ctx, types.NamespacedName{Name: d.Ceiling}, &role); {
	case apierrors.IsNotFound(err):
		// The ClusterRole watch wakes us; the poll is a backstop.
		return halt(ReasonPolicyCeilingMissing, fmt.Sprintf("ceiling ClusterRole %q named by a ChartPolicy for this System does not exist", d.Ceiling), "PolicyCeilingMissing", reconcile.Result{RequeueAfter: systemRetry}, nil)
	case err != nil:
		r.log().Error("read ceiling ClusterRole", "environment", env.Name, "ceiling", d.Ceiling, "err", err)
		return halt(ReasonResolveFailed, "reading the ceiling ClusterRole failed (details in the manager log)", "CeilingGet", reconcile.Result{}, fmt.Errorf("get ceiling ClusterRole: %w", err))
	}
	if why := ceilingProblem(&role); why != "" {
		return halt(ReasonPolicyCeilingInvalid, fmt.Sprintf("ceiling ClusterRole %q cannot be used: %s", d.Ceiling, why), "PolicyCeilingInvalid", reconcile.Result{RequeueAfter: systemRetry}, nil)
	}
	return d, nil, nil
}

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
