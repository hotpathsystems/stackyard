// Package controller wires resolve, render and apply into the Environment
// reconciler. It is the only package that imports the others.
package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/apply"
	"github.com/hotpathsystems/stackyard/internal/deps"
	"github.com/hotpathsystems/stackyard/internal/github"
	"github.com/hotpathsystems/stackyard/internal/registry"
	"github.com/hotpathsystems/stackyard/internal/render"
	"github.com/hotpathsystems/stackyard/internal/resolve"
)

const (
	Finalizer = "stackyard.dev/teardown"
	// KeepRevisions is how many Revisions are kept per Environment.
	KeepRevisions = 5
	// AnnotationSequence orders an Environment's Revisions (monotonic, set by the controller).
	AnnotationSequence = "stackyard.dev/sequence"
	// AnnotationOrphan, set to "true" on an Environment, makes teardown leave its objects in place.
	AnnotationOrphan = "stackyard.dev/orphan-on-delete"

	CondResolved          = "Resolved"
	CondDependenciesReady = "DependenciesReady"
	CondDeployed          = "Deployed"
	CondReady             = "Ready"

	fetchTimeout     = 30 * time.Second
	idxStatusNS      = "status.namespace"
	resolveRetry     = time.Minute
	refRetry         = 5 * time.Minute
	imageRetry       = 30 * time.Second
	idxSystemClasses = "spec.classNames"
	// DefaultResolutionTimeout is how long an image may stay missing before
	// Resolved reports ResolutionTimedOut.
	DefaultResolutionTimeout = 15 * time.Minute
	systemRetry              = 30 * time.Second
	pruneRetry               = time.Minute
	defaultPoll              = 10 * time.Second
	defaultReadyPoll         = 5 * time.Minute
)

// +kubebuilder:rbac:groups=stackyard.dev,resources=environments,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=stackyard.dev,resources=environments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=stackyard.dev,resources=environments/finalizers,verbs=update
// +kubebuilder:rbac:groups=stackyard.dev,resources=systems,verbs=get;list;watch
// +kubebuilder:rbac:groups=stackyard.dev,resources=dependencyclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=stackyard.dev,resources=environmentrevisions,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts;resourcequotas;limitranges,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=stackyard.dev,resources=chartpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch
// ChartPolicy's writes (bind on ceilings, ClusterRoleBinding create, ClusterRole delete) are NOT here: they live in
// config/rbac/chartpolicy-clusterrole.yaml, which the chart installs only with the admission policies that confine them.
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=get;list;watch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=bind,resourceNames=stackyard-env-apply
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterrolebindings,verbs=get;list
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=impersonate,resourceNames=stackyard-apply

// EnvironmentReconciler drives an Environment through resolve, render,
// validate and apply. Reconcile is idempotent and driven by status.
type EnvironmentReconciler struct {
	client.Client
	APIReader     client.Reader // uncached reads: readiness, teardown, revision sequencing
	Scheme        *runtime.Scheme
	Charts        *github.TarballClient
	Archives      *github.ArchiveClient // nil: components with an external chart cannot resolve
	Refs          resolve.Refs          // nil: only commit+imageDigest pins resolve
	Images        resolve.Images        // nil: imageDigest is required
	Tag           *template.Template
	Now           func() time.Time // defaults to time.Now
	Applier       *apply.Applier
	RESTMapper    meta.RESTMapper      // which custom kinds the cluster serves, and their scope
	Providers     deps.Registry        // by class type; a System with dependencies needs one per type
	Recorder      record.EventRecorder // optional
	Log           *slog.Logger
	MaxConcurrent int
	// RequeueAfter is the poll interval while workloads are not Available;
	// ReadyRequeueAfter is the resync interval once Ready.
	RequeueAfter      time.Duration
	ReadyRequeueAfter time.Duration
	// ResolutionTimeout bounds ImageNotFound before ResolutionTimedOut;
	// DefaultResolutionTimeout when zero.
	ResolutionTimeout time.Duration
	// DependencyTimeout is how long teardown may wait on a dependency before
	// Deprovisioned reports DependencyStuck; DefaultDependencyTimeout when zero.
	DependencyTimeout time.Duration
	// MaxEnvironments caps Environments across all namespaces; DefaultMaxEnvironments when zero.
	MaxEnvironments int
}

// preview is the preview Ingress setting (nil: previews off).
func (r *EnvironmentReconciler) preview() *apply.Preview {
	if r.Applier == nil {
		return nil
	}
	return r.Applier.Preview
}

func (r *EnvironmentReconciler) previewInput(ns string) render.PreviewInput {
	p := r.preview()
	if p == nil {
		return render.PreviewInput{}
	}
	return render.PreviewInput{Host: p.Host(ns), Class: p.Class, Annotations: p.Annotations, Pinned: p.Pinned, Domain: p.Domain, Subdomains: p.Subdomains, Prefixes: p.Prefixes}
}

// dropStaleIngresses deletes the applied Ingresses when previews are off or
// their settings changed since the last successful apply (status.appliedPreview),
// and reports whether it did. Off, no Ingress may stay; changed, the chart may
// no longer pass the fence, and a re-render recreates what still does.
func (r *EnvironmentReconciler) dropStaleIngresses(ctx context.Context, env *v1.Environment, ns string) (bool, error) {
	cur := r.preview().Fingerprint()
	if (cur != "" && cur == env.Status.AppliedPreview) || !slices.ContainsFunc(env.Status.Inventory, apply.IsIngress) {
		return false, nil
	}
	gone, rest, err := r.Applier.DropIngresses(ctx, env, ns, env.Status.Inventory)
	if err != nil {
		r.log().Error("delete Ingresses for a stale preview host", "environment", env.Name, "err", err)
		stop(env, CondDeployed, metav1.ConditionFalse, ReasonApplyFailed, "deleting Ingresses for stale preview settings failed (details in the manager log)")
		failed("PreviewDrop")
		return false, fmt.Errorf("drop stale Ingresses: %w", err)
	}
	env.Status.Inventory, env.Status.Host = rest, ""
	r.event(env, corev1.EventTypeNormal, ReasonPreviewHostChanged, fmt.Sprintf("deleted %d Ingress(es) for changed or disabled preview settings; re-rendering", len(gone)))
	return true, nil
}

func (r *EnvironmentReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// jitter adds up to a tenth so that environments do not resync in lockstep.
func jitter(d time.Duration) time.Duration {
	if d < 10 {
		return d
	}
	return d + rand.N(d/10) //nolint:gosec // G404: jitter, not a secret
}

// SetupWithManager registers the reconciler. It watches Environments (spec
// changes and deletion), the Deployments stackyard applied, and Systems.
func (r *EnvironmentReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	if r.Applier == nil || r.Applier.Reader == nil {
		return errors.New("Applier.Reader (uncached) is required: cluster-wide RBAC must never be cached")
	}
	err := mgr.GetFieldIndexer().IndexField(ctx, &v1.Environment{}, idxStatusNS, func(o client.Object) []string {
		if ns := o.(*v1.Environment).Status.Namespace; ns != "" {
			return []string{ns}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("index %s: %w", idxStatusNS, err)
	}
	err = mgr.GetFieldIndexer().IndexField(ctx, &v1.System{}, idxSystemClasses, func(o client.Object) []string {
		var names []string
		for _, d := range o.(*v1.System).Spec.Dependencies {
			names = append(names, d.AllowedClasses...)
			names = append(names, d.DefaultClass)
		}
		slices.Sort(names)
		return slices.Compact(names)
	})
	if err != nil {
		return fmt.Errorf("index %s: %w", idxSystemClasses, err)
	}
	deleting := predicate.NewPredicateFuncs(func(o client.Object) bool { return !o.GetDeletionTimestamp().IsZero() })
	envMetrics.reader.Store(&r.Client)
	// Annotations (extend, pinned) do not bump generation.
	toEnv := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		return r.envsInNamespace(ctx, o, "GuardrailWatchList")
	})
	b := ctrl.NewControllerManagedBy(mgr).
		For(&v1.Environment{}, builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}, deleting))).
		Watches(&appsv1.Deployment{}, handler.EnqueueRequestsFromMapFunc(r.envsForDeployment)).
		Watches(&v1.System{}, handler.EnqueueRequestsFromMapFunc(r.envsForSystem)).
		Watches(&v1.DependencyClass{}, handler.EnqueueRequestsFromMapFunc(r.envsForClass)).
		Watches(&v1.ChartPolicy{}, handler.EnqueueRequestsFromMapFunc(r.envsForPolicy)).
		Watches(&rbacv1.ClusterRole{}, handler.EnqueueRequestsFromMapFunc(r.envsForCeiling)).
		// Guardrails (cache limited to our label): delete, or a content edit. Quota
		// status and our own no-op re-applies must not wake us.
		Watches(&networkingv1.NetworkPolicy{}, toEnv, builder.WithPredicates(guardrailEdited(func(a, b *networkingv1.NetworkPolicy) bool { return a.Generation == b.Generation }))).
		Watches(&rbacv1.RoleBinding{}, toEnv, builder.WithPredicates(guardrailEdited(func(a, b *rbacv1.RoleBinding) bool {
			return equality.Semantic.DeepEqual(a.Subjects, b.Subjects) && a.RoleRef == b.RoleRef
		}))).
		Watches(&corev1.ResourceQuota{}, toEnv, builder.WithPredicates(guardrailEdited(func(a, b *corev1.ResourceQuota) bool {
			return equality.Semantic.DeepEqual(a.Spec, b.Spec)
		}))).
		Watches(&corev1.LimitRange{}, toEnv, builder.WithPredicates(guardrailEdited(func(a, b *corev1.LimitRange) bool {
			return equality.Semantic.DeepEqual(a.Spec, b.Spec)
		}))).
		Watches(&corev1.ServiceAccount{}, toEnv, builder.WithPredicates(guardrailEdited(func(a, b *corev1.ServiceAccount) bool {
			return equality.Semantic.DeepEqual(a.AutomountServiceAccountToken, b.AutomountServiceAccountToken) &&
				equality.Semantic.DeepEqual(a.Secrets, b.Secrets)
		}))).
		WithOptions(controller.Options{MaxConcurrentReconciles: max(r.MaxConcurrent, 1)})
	return b.Complete(r)
}

// guardrailEdited enqueues on Delete, and on Update when the labels or what
// same reports as content changed. Create events are ignored.
func guardrailEdited[T client.Object](same func(a, b T) bool) predicate.Funcs {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, n := e.ObjectOld.(T), e.ObjectNew.(T)
			return !maps.Equal(o.GetLabels(), n.GetLabels()) || !same(o, n)
		},
	}
}

func (r *EnvironmentReconciler) envsForDeployment(ctx context.Context, o client.Object) []reconcile.Request {
	return r.envsInNamespace(ctx, o, "DeploymentWatchList")
}

// envsInNamespace maps an object in a workload namespace to its Environment.
func (r *EnvironmentReconciler) envsInNamespace(ctx context.Context, o client.Object, metric string) []reconcile.Request {
	var list v1.EnvironmentList
	if err := r.List(ctx, &list, client.MatchingFields{idxStatusNS: o.GetNamespace()}); err != nil {
		failed(metric)
		r.log().Error("list environments for workload namespace", "metric", metric, "namespace", o.GetNamespace(), "err", err)
		return nil
	}
	return requestsFor(list.Items, func(*v1.Environment) bool { return true })
}

func (r *EnvironmentReconciler) envsForSystem(ctx context.Context, o client.Object) []reconcile.Request {
	var list v1.EnvironmentList
	if err := r.List(ctx, &list, client.InNamespace(o.GetNamespace())); err != nil {
		failed("SystemWatchList")
		r.log().Error("list environments for system", "system", o.GetName(), "err", err)
		return nil
	}
	return requestsFor(list.Items, func(e *v1.Environment) bool { return e.Spec.SystemName == o.GetName() })
}

// requestsFor makes a reconcile request for each of envs that keep accepts.
func requestsFor(envs []v1.Environment, keep func(*v1.Environment) bool) []reconcile.Request {
	var reqs []reconcile.Request
	for i := range envs {
		if keep(&envs[i]) {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&envs[i])})
		}
	}
	return reqs
}

// envsForClass wakes the Environments of every System that names the class.
func (r *EnvironmentReconciler) envsForClass(ctx context.Context, o client.Object) []reconcile.Request {
	var systems v1.SystemList
	if err := r.List(ctx, &systems, client.MatchingFields{idxSystemClasses: o.GetName()}); err != nil {
		// The wake-up is lost, not the work: the Environments' own resync
		// (every 1-5 minutes while they wait on the class) picks the class up.
		failed("ClassWatchList")
		r.log().Error("list systems for class", "class", o.GetName(), "err", err)
		return nil
	}
	var reqs []reconcile.Request
	for i := range systems.Items {
		reqs = append(reqs, r.envsForSystem(ctx, &systems.Items[i])...)
	}
	return reqs
}

// conflictRetry is the base delay (plus equal jitter) after a lost status-patch race.
const conflictRetry = 100 * time.Millisecond

func (r *EnvironmentReconciler) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

func (r *EnvironmentReconciler) event(env *v1.Environment, eventType, reason, msg string) {
	if r.Recorder != nil {
		if len(msg) > 1000 {
			msg = msg[:1000] + "..."
		}
		r.Recorder.Event(env, eventType, reason, msg)
	}
}

// Reconcile implements reconcile.Reconciler.
func (r *EnvironmentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var env v1.Environment
	if err := r.Get(ctx, req.NamespacedName, &env); err != nil {
		if apierrors.IsNotFound(err) {
			r.Applier.Forget(req.NamespacedName)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if !env.DeletionTimestamp.IsZero() {
		return r.teardown(ctx, &env)
	}
	if before := env.DeepCopy(); controllerutil.AddFinalizer(&env, Finalizer) {
		// Patch only metadata: an Update re-serialises the spec (ttl "72h" →
		// "72h0m0s") and bumps generation. Carry on instead of waiting for an event.
		if err := r.Patch(ctx, &env, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			failed("Finalizer")
			return ctrl.Result{}, fmt.Errorf("add finalizer: %w", err)
		}
	}

	orig := env.DeepCopy()
	left, hasTTL, warn := r.ttl(&env)
	var events []pendingEvent
	if hasTTL && left <= 0 {
		if !pinned(&env) {
			return r.expire(ctx, &env)
		}
		if r.pin(&env) {
			events = append(events, pendingEvent{corev1.EventTypeNormal, ReasonPinned, pinnedMsg})
		}
	}
	if warn > 0 {
		events = append(events, pendingEvent{corev1.EventTypeWarning, ReasonExpiringSoon,
			fmt.Sprintf("expires at %s (within %s); change the value of annotation %s to extend", env.Status.ExpiryTime.UTC().Format(time.RFC3339), warn, AnnotationExtend)})
	}
	res, err := r.deploy(ctx, &env, orig)
	if hasTTL && left > 0 {
		res, err = withWake(res, err, left)
	}
	env.Status.ObservedGeneration = env.Generation
	if !equality.Semantic.DeepEqual(orig.Status, env.Status) {
		if perr := r.Status().Patch(ctx, &env, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); perr != nil {
			if apierrors.IsConflict(perr) { // lost an optimistic-lock race: routine under load
				r.log().Debug("status patch conflict, requeueing", "environment", env.Name)
				if err != nil {
					return res, err // a real deploy error is never dropped for a routine race
				}
				return ctrl.Result{RequeueAfter: conflictRetry + rand.N(conflictRetry)}, nil //nolint:gosec // G404: jitter, not a secret
			}
			failed("StatusPatch")
			if err != nil {
				r.log().Error("reconcile failed and status patch failed", "environment", env.Name, "err", err)
			}
			// Never wrapped with a terminal error: a lost status write must be retried.
			return ctrl.Result{}, fmt.Errorf("patch status: %w", perr)
		}
	}
	for _, e := range events { // only once the state they describe is stored
		r.event(&env, e.typ, e.reason, e.msg)
	}
	return res, err
}

// stop records a not-Ready outcome for cond and marks the conditions after it
// Unknown so stale Trues are not left behind. Ready mirrors the reason.
func stop(env *v1.Environment, cond string, status metav1.ConditionStatus, reason, msg string) {
	order := []string{CondResolved, CondDependenciesReady, CondDeployed}
	setCond(env, cond, status, reason, msg)
	if i := slices.Index(order, cond); i >= 0 {
		for _, later := range order[i+1:] {
			setCond(env, later, metav1.ConditionUnknown, ReasonBlocked, "waiting on "+cond)
		}
	}
	setCond(env, CondReady, metav1.ConditionFalse, reason, msg)
}

func setCond(env *v1.Environment, t string, s metav1.ConditionStatus, reason, msg string) {
	if len(msg) > 4000 {
		msg = msg[:4000] + "..."
	}
	meta.SetStatusCondition(&env.Status.Conditions, metav1.Condition{
		Type: t, Status: s, Reason: reason, Message: msg, ObservedGeneration: env.Generation,
	})
}

// orig is the Environment as read; deploy may write status early (see provision) and keeps its resourceVersion current.
func (r *EnvironmentReconciler) deploy(ctx context.Context, env, orig *v1.Environment) (ctrl.Result, error) {
	if env.Spec.Trust == v1.TrustUntrusted {
		stop(env, CondResolved, metav1.ConditionFalse, v1.ReasonUntrustedNotSupported, "trust: Untrusted is not supported in v0.1")
		failed("UntrustedNotSupported")
		return ctrl.Result{}, reconcile.TerminalError(errors.New("untrusted environments are not supported"))
	}

	var sys v1.System
	if err := r.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: env.Spec.SystemName}, &sys); err != nil {
		if apierrors.IsNotFound(err) {
			// The System watch re-queues us when it appears; the timer is a backstop.
			stop(env, CondResolved, metav1.ConditionFalse, ReasonSystemNotFound, fmt.Sprintf("System %q not found", env.Spec.SystemName))
			failed("SystemNotFound")
			return ctrl.Result{RequeueAfter: systemRetry}, nil
		}
		failed("SystemGet")
		return ctrl.Result{}, fmt.Errorf("get system: %w", err)
	}

	policy, halt, err := r.checkPolicy(ctx, env, &sys)
	if halt != nil {
		return *halt, err
	}

	// An existing namespace converges now, so a policy that no longer allows
	// something revokes it even if the render below is refused: first the chart's
	// RBAC objects of kinds no longer allowed (through the apply identity, whose
	// grants are still there), then the grants themselves.
	granted, revoked := false, false
	if ns := env.Status.Namespace; ns != "" {
		usable, err := r.namespaceUsable(ctx, ns)
		if err != nil {
			return ctrl.Result{}, err
		}
		if usable {
			if revoked, err = r.revokeKinds(ctx, env, ns, policy); err != nil {
				return ctrl.Result{}, err
			}
			dropped, err := r.dropStaleIngresses(ctx, env, ns)
			if err != nil {
				return ctrl.Result{}, err
			}
			revoked = revoked || dropped
			if res, err := r.ensureGrants(ctx, env, ns, policy); res != (ctrl.Result{}) || err != nil {
				return res, err
			}
			granted = true
		}
	}

	classes, err := r.classesFor(ctx, env, &sys)
	if err != nil {
		stop(env, CondResolved, metav1.ConditionFalse, ReasonResolveFailed, "reading DependencyClasses failed (details in the manager log)")
		failed("ClassGet")
		return ctrl.Result{}, err
	}
	switch msg, err := r.capacity(ctx, env, &sys, classes); {
	case err != nil:
		stop(env, CondResolved, metav1.ConditionFalse, ReasonResolveFailed, "counting environments failed (details in the manager log)")
		failed("CapacityList")
		return ctrl.Result{}, err
	case msg != "":
		// Steady state, not a fault: no reconcile_errors_total.
		stop(env, CondResolved, metav1.ConditionFalse, v1.ReasonCapacityExceeded, msg)
		return ctrl.Result{RequeueAfter: capacityRetry}, nil
	}
	// A key the System doesn't define is a typo unless it was in the spec at
	// the last successful resolve: then the System dropped it, and ignoring it
	// is what tears a removed dependency down.
	if err := resolve.UnknownOverrides(env, &sys, nil); err != nil {
		if err := resolve.UnknownOverrides(env, &sys, env.Status.KnownOverrides); err != nil {
			return r.resolveFailure(ctx, env, policy, err)
		}
		r.log().Info("ignoring keys the System no longer defines", "environment", env.Name, "namespace", env.Namespace, "keys", err.Error())
	}
	done := phase("resolve")
	spec, err := resolve.Resolve(ctx, env, &sys, classes, resolve.Deps{Refs: r.Refs, Images: r.Images, Archives: archives(r.Archives), Tag: r.Tag})
	done()
	if err != nil {
		return r.resolveFailure(ctx, env, policy, err)
	}
	env.Status.KnownOverrides = resolve.OverrideKeys(env)
	setCond(env, CondResolved, metav1.ConditionTrue, ReasonResolved, "all components are resolved to commits and digests")

	bindings, egress, stopped, err := r.provision(ctx, env, orig, spec.Dependencies, classes)
	if stopped != nil {
		return *stopped, err
	}

	rev, err := r.ensureRevision(ctx, env, spec)
	if err != nil {
		failed("RevisionCreate")
		return ctrl.Result{}, fmt.Errorf("ensure revision: %w", err)
	}
	env.Status.DesiredRevision = rev.Name

	// ponytail: an applied revision's workloads are not re-rendered, so
	// out-of-band drift is not corrected until the revision changes or one of
	// its Deployments disappears. Re-apply on a timer if that proves too weak.
	//
	// Deployed is only False after a failed apply; stop() leaves it Unknown
	// while an earlier stage (a flapping dependency, a resolve error) is
	// failing, and that must not force a re-fetch and re-apply of a revision
	// that is still running.
	needApply := env.Status.AppliedRevision != rev.Name || meta.IsStatusConditionFalse(env.Status.Conditions, CondDeployed) ||
		revoked || // re-render: the chart still has the kinds, and is now refused
		env.Status.AppliedPreview != r.preview().Fingerprint() || // preview settings changed (or turned on) since the last apply
		env.Status.AppliedPolicy != policy.fingerprint() // custom kind rules changed since the last apply
	if !needApply {
		_, missing, err := r.inventoryDeployments(ctx, env)
		if err != nil {
			failed("ListDeployments")
			return ctrl.Result{}, err
		}
		needApply = len(missing) > 0
	}

	var objs []*unstructured.Unstructured
	if needApply {
		var res *ctrl.Result
		if objs, res, err = r.renderAll(ctx, env, rev, policy); res != nil {
			return *res, err
		}
	}
	ns, err := r.Applier.EnsureNamespace(ctx, env, egress, policy.PodSecurity)
	if err != nil {
		reason := ReasonNamespaceFailed
		if errors.Is(err, apply.ErrNamespaceConflict) {
			reason = ReasonNamespaceConflict
			err = reconcile.TerminalError(err)
		}
		stop(env, CondDeployed, metav1.ConditionFalse, reason, err.Error())
		failed(reason)
		return ctrl.Result{}, err
	}
	env.Status.Namespace = ns
	if !granted {
		if res, err := r.ensureGrants(ctx, env, ns, policy); res != (ctrl.Result{}) || err != nil {
			return res, err
		}
	}
	if len(bindings) > 0 {
		// Before the chart: its pods read these Secrets.
		if err := r.Applier.ApplyBindings(ctx, env, ns, bindings); err != nil {
			if res, ok := r.rbacPropagating(ctx, env, ns, err); ok {
				return res, nil
			}
			r.log().Error("apply binding Secrets", "environment", env.Name, "namespace", ns, "err", err)
			stop(env, CondDeployed, metav1.ConditionFalse, ReasonBindingFailed, "writing the binding Secrets failed (details in the manager log)")
			failed("BindingFailed")
			return ctrl.Result{}, fmt.Errorf("apply bindings: %w", err)
		}
	}
	if needApply {
		done = phase("apply")
		inv, err := r.Applier.Apply(ctx, env, ns, objs, env.Status.Inventory)
		done()
		env.Status.Inventory = inv
		if err != nil {
			if res, ok := r.rbacPropagating(ctx, env, ns, err); ok {
				return res, nil
			}
			if errors.Is(err, apply.ErrClusterObjectConflict) {
				stop(env, CondDeployed, metav1.ConditionFalse, ReasonClusterObjectConflict, err.Error())
				failed("ClusterObjectConflict")
				return ctrl.Result{RequeueAfter: pruneRetry}, nil // the owner may go away; nothing is ever taken over
			}
			if ceilingForbidden(err) {
				// An RBAC or custom-kind object over the ChartPolicy ceiling. The admin may widen the
				// ceiling (the ClusterRole watch wakes us); the timer is a backstop.
				stop(env, CondDeployed, metav1.ConditionFalse, ReasonApplyForbidden, forbiddenMessage(err))
				failed("ApplyForbidden")
				return ctrl.Result{RequeueAfter: systemRetry}, nil
			}
			stop(env, CondDeployed, metav1.ConditionFalse, ReasonApplyFailed, err.Error())
			failed("ApplyFailed")
			return ctrl.Result{}, fmt.Errorf("apply: %w", err)
		}
		env.Status.AppliedRevision = rev.Name
		env.Status.AppliedPreview = r.preview().Fingerprint()
		env.Status.AppliedPolicy = policy.fingerprint()
		env.Status.Host = ""
		if slices.ContainsFunc(inv, apply.IsIngress) {
			env.Status.Host = r.preview().Host(ns)
		}
		setCond(env, CondDeployed, metav1.ConditionTrue, ReasonApplied, "revision "+rev.Name+" applied")
	}

	if !needApply {
		// Nothing to apply, but a blocked stage may have left Deployed Unknown.
		setCond(env, CondDeployed, metav1.ConditionTrue, ReasonApplied, "revision "+rev.Name+" applied")
	}
	res, err := r.readiness(ctx, env, policy)
	if err != nil {
		return res, err
	}
	if perr := r.pruneRevisions(ctx, env); perr != nil {
		// Housekeeping: never fails the deploy, but is retried.
		failed("RevisionPrune")
		r.log().Warn("prune revisions", "environment", env.Name, "err", perr)
		if res.RequeueAfter == 0 || res.RequeueAfter > pruneRetry {
			res.RequeueAfter = pruneRetry
		}
	}
	return res, nil
}

// classesFor reads the DependencyClasses the System's dependencies would use,
// by name; classes that do not exist are left out.
func (r *EnvironmentReconciler) classesFor(ctx context.Context, env *v1.Environment, sys *v1.System) (map[string]v1.DependencyClass, error) {
	classes := map[string]v1.DependencyClass{}
	for _, d := range sys.Spec.Dependencies {
		name := classNameFor(env, d)
		var c v1.DependencyClass
		switch err := r.Get(ctx, types.NamespacedName{Name: name}, &c); {
		case apierrors.IsNotFound(err):
		case err != nil:
			return nil, fmt.Errorf("get DependencyClass %q: %w", name, err)
		default:
			classes[name] = c
		}
	}
	return classes, nil
}

// resolveFailure turns a resolution error into a Resolved=False condition, a
// metric and the result to return. Condition messages never carry transport
// errors (they embed URLs and response bodies); the detail goes to the log.
// Only faults that no retry can fix are terminal; branches, images and
// classes may all appear later.
//
// A Ready environment whose resolution fails transiently keeps running its
// applied revision, so it stays Ready and Deployed: only Resolved goes False.
func (r *EnvironmentReconciler) resolveFailure(ctx context.Context, env *v1.Environment, policy policyDecision, err error) (ctrl.Result, error) {
	var (
		rl       *github.RateLimitedError
		ce       *resolve.ClassError
		le       *registry.LookupError
		se       *github.StatusError
		res      ctrl.Result
		terminal bool
		retryErr error
	)
	r.log().Warn("resolve failed", "environment", env.Name, "namespace", env.Namespace, "err", err)
	reason, msg := ReasonResolveFailed, "resolution failed: upstream error (details in the manager log)"
	switch {
	case errors.Is(err, resolve.ErrFork):
		reason, msg, terminal = v1.ReasonUntrustedNotSupported, err.Error(), true
	case errors.Is(err, registry.ErrRegistryNotAllowed):
		reason, msg, terminal = ReasonRegistryNotAllowed, err.Error(), true
	case errors.Is(err, github.ErrInvalidRef):
		reason, msg, terminal = ReasonInvalidRef, err.Error(), true
	case errors.As(err, &rl):
		reason, msg = v1.ReasonRateLimited, err.Error()
		res.RequeueAfter = max(rl.Reset.Sub(r.now()), time.Second) + rand.N(10*time.Second) //nolint:gosec // G404: jitter, not a secret
	case errors.Is(err, github.ErrNotFound):
		reason, msg, res.RequeueAfter = ReasonRefNotFound, err.Error(), refRetry
	case errors.Is(err, registry.ErrImageNotFound):
		reason, msg, res.RequeueAfter = ReasonImageNotFound, err.Error(), imageRetry
		// CI may lag the commit; stop waiting (but keep polling) after the
		// timeout. The clock only runs for the same image and spec: a ref that
		// moved, or an edited Environment, starts a new wait.
		if c := meta.FindStatusCondition(env.Status.Conditions, CondResolved); c != nil && c.Status == metav1.ConditionFalse &&
			waiting(c.Reason) && c.Message == msg && c.ObservedGeneration == env.Generation &&
			r.now().Sub(c.LastTransitionTime.Time) > cmp.Or(r.ResolutionTimeout, DefaultResolutionTimeout) {
			reason, res.RequeueAfter = ReasonResolutionTimedOut, refRetry
		}
	// An external chart archive (System chart.url): wrong URL or a refused archive.
	case errors.Is(err, github.ErrNoChart), errors.As(err, &se) && se.Code == 404:
		reason, msg, res.RequeueAfter = ReasonChartNotFound, err.Error(), refRetry
	case errors.Is(err, github.ErrBadArchive):
		reason, msg, res.RequeueAfter = ReasonChartRejected, err.Error(), refRetry
	case errors.As(err, &se) && se.RateLimited:
		reason, msg, res.RequeueAfter = v1.ReasonRateLimited, err.Error(), max(se.RetryAfter, refRetry)
	case errors.As(err, &se) && (se.Code == 401 || se.Code == 403):
		reason, msg, res.RequeueAfter = ReasonFetchUnauthorized, err.Error(), refRetry
	case errors.Is(err, resolve.ErrUnknownOverride):
		// Fixed by editing the Environment or System, both of which are watched.
		reason, msg, res.RequeueAfter = ReasonUnknownOverride, err.Error(), resolveRetry
	case errors.As(err, &ce):
		reason, msg, res.RequeueAfter = ce.Reason, err.Error(), resolveRetry
	default:
		if errors.As(err, &le) {
			msg = err.Error() // LookupError text is safe by construction
		}
		retryErr = fmt.Errorf("resolve: %w", err)
	}
	failed(reason)

	// LastTransitionTime survives a change of reason while the status stays
	// False; restart it unless this is the same unbroken failure.
	if c := meta.FindStatusCondition(env.Status.Conditions, CondResolved); c != nil {
		same := c.Message == msg && c.ObservedGeneration == env.Generation && (c.Reason == reason || waiting(c.Reason) && waiting(reason))
		if !same {
			meta.RemoveStatusCondition(&env.Status.Conditions, CondResolved)
		}
	}

	if !terminal && env.Status.AppliedRevision != "" && env.Status.ObservedGeneration == env.Generation {
		setCond(env, CondResolved, metav1.ConditionFalse, reason, msg)
		ready, rerr := r.readiness(ctx, env, policy)
		if rerr != nil {
			return ready, rerr
		}
		retry := res.RequeueAfter
		if retryErr != nil {
			retry = systemRetry
		}
		if retry > 0 && (ready.RequeueAfter == 0 || retry < ready.RequeueAfter) {
			ready.RequeueAfter = retry
		}
		return ready, nil
	}

	stop(env, CondResolved, metav1.ConditionFalse, reason, msg)
	switch {
	case terminal:
		return res, reconcile.TerminalError(errors.New(msg))
	case retryErr != nil:
		return res, retryErr
	}
	return res, nil
}

func waiting(reason string) bool {
	return reason == ReasonImageNotFound || reason == ReasonResolutionTimedOut
}

// ensureRevision creates the immutable Revision for spec if absent, stamping
// it with the next sequence number. Re-selecting an older Revision bumps its
// sequence so that "newest" always means "most recently desired".
func (r *EnvironmentReconciler) ensureRevision(ctx context.Context, env *v1.Environment, spec v1.EnvironmentRevisionSpec) (*v1.EnvironmentRevision, error) {
	name := resolve.RevisionName(env.Name, spec.Hash)
	if env.Status.DesiredRevision == name {
		var rev v1.EnvironmentRevision
		if err := r.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: name}, &rev); err == nil {
			return &rev, nil
		}
	}
	var list v1.EnvironmentRevisionList
	if err := r.APIReader.List(ctx, &list, client.InNamespace(env.Namespace)); err != nil {
		return nil, fmt.Errorf("list revisions: %w", err)
	}
	var (
		maxSeq   int
		existing *v1.EnvironmentRevision
	)
	for i := range list.Items {
		rev := &list.Items[i]
		if !metav1.IsControlledBy(rev, env) {
			continue
		}
		maxSeq = max(maxSeq, sequence(rev))
		if rev.Name == name {
			existing = rev
		}
	}
	if existing != nil {
		if sequence(existing) < maxSeq {
			orig := existing.DeepCopy()
			setSequence(existing, maxSeq+1)
			if err := r.Patch(ctx, existing, client.MergeFrom(orig)); err != nil {
				return nil, fmt.Errorf("bump revision sequence: %w", err)
			}
		}
		return existing, nil
	}
	rev := &v1.EnvironmentRevision{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace},
		Spec:       spec,
	}
	setSequence(rev, maxSeq+1)
	if err := controllerutil.SetControllerReference(env, rev, r.Scheme); err != nil {
		return nil, fmt.Errorf("set owner: %w", err)
	}
	if err := r.Create(ctx, rev); client.IgnoreAlreadyExists(err) != nil {
		return nil, fmt.Errorf("create: %w", err)
	}
	return rev, nil
}

func sequence(rev *v1.EnvironmentRevision) int {
	n, _ := strconv.Atoi(rev.Annotations[AnnotationSequence])
	return n
}

func setSequence(rev *v1.EnvironmentRevision, n int) {
	if rev.Annotations == nil {
		rev.Annotations = map[string]string{}
	}
	rev.Annotations[AnnotationSequence] = strconv.Itoa(n)
}

// renderAll fetches, renders and validates every component. A non-nil result
// means the reconcile must stop and return it with the error.
func (r *EnvironmentReconciler) renderAll(ctx context.Context, env *v1.Environment, rev *v1.EnvironmentRevision, policy policyDecision) ([]*unstructured.Unstructured, *ctrl.Result, error) {
	ns := apply.NamespaceName(env.UID, env.Name)
	bindings := map[string]string{}
	for _, d := range rev.Spec.Dependencies {
		bindings[d.Name] = d.BindingSecretName
	}

	defer phase("render")()
	custom, err := r.customInput(policy)
	if err != nil {
		r.log().Error("map custom kinds", "environment", env.Name, "err", err)
		stop(env, CondDeployed, metav1.ConditionFalse, ReasonResolveFailed, "mapping custom kinds failed (details in the manager log)")
		failed("CustomScope")
		return nil, &ctrl.Result{}, err
	}
	var (
		all  []*unstructured.Unstructured
		seen = map[v1.InventoryRef]bool{}
	)
	for _, c := range rev.Spec.Components {
		files, vals, err := r.fetch(ctx, c, ns, env.Name)
		if err != nil {
			res, err := r.fetchFailure(env, c.Name, err, moving(env, c.Name))
			return nil, &res, err
		}
		images := map[string]string{c.Image.Repository: c.Image.Digest}
		for _, x := range c.ExtraImages {
			images[x.Repository] = x.Digest
		}
		objs, err := render.Render(ctx, files, render.Input{
			Environment: env.Name, Namespace: ns, Image: c.Image.Repository + "@" + c.Image.Digest, Images: images, Bindings: bindings, Values: vals,
			System: env.Namespace + "/" + env.Spec.SystemName, AllowRBAC: policy.Kinds,
			Preview: r.previewInput(ns), Custom: custom, BindableClusterRoles: policy.Bindable,
		})
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				stop(env, CondDeployed, metav1.ConditionFalse, ReasonRenderTimeout, fmt.Sprintf("component %q: %v", c.Name, err))
				failed("RenderTimeout")
				return nil, &ctrl.Result{}, fmt.Errorf("render component %q: %w", c.Name, err) // retryable
			}
			stop(env, CondDeployed, metav1.ConditionFalse, v1.ReasonRenderRejected, fmt.Sprintf("component %q: %v", c.Name, err))
			failed("RenderRejected")
			if missingCRD(custom, err) {
				// Nothing watches CRDs, so poll: installing one must not leave the environment stuck.
				return nil, &ctrl.Result{RequeueAfter: systemRetry}, nil
			}
			res, err := chartFault(moving(env, c.Name), fmt.Errorf("component %q: %w", c.Name, err))
			return nil, &res, err
		}
		for _, o := range objs {
			gvk := o.GroupVersionKind()
			ref := v1.InventoryRef{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind, Name: o.GetName()}
			if seen[ref] {
				msg := fmt.Sprintf("component %q: %s %q is rendered more than once", c.Name, gvk.Kind, o.GetName())
				stop(env, CondDeployed, metav1.ConditionFalse, v1.ReasonRenderRejected, msg)
				failed("RenderRejected")
				res, err := chartFault(moving(env, c.Name), errors.New(msg))
				return nil, &res, err
			}
			seen[ref] = true
		}
		all = append(all, objs...)
	}
	return all, nil, nil
}

// fetch returns the chart files and the values to render a component with:
// the chart at its path, or its external archive with the path's values and
// template files layered on, plus the System's inline values.
func (r *EnvironmentReconciler) fetch(ctx context.Context, c v1.RevisionComponent, ns, env string) (map[string][]byte, map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	src := c.ChartSource
	files, err := r.Charts.FetchChart(ctx, src.Repo, src.Commit, src.Path)
	if err != nil {
		return nil, nil, err
	}
	var vals map[string]any
	if a := src.Archive; a != nil {
		if r.Archives == nil {
			return nil, nil, fmt.Errorf("%w: chart.url needs the manager flag --chart-url-prefix (Helm value chartUrlPrefixes), which is unset", github.ErrInvalidRef)
		}
		chart, err := r.Archives.Fetch(ctx, a.URL, a.Digest)
		if err != nil {
			return nil, nil, err
		}
		if files, vals, err = render.Layer(chart, files, a.ValuesFiles, a.TemplateFiles); err != nil {
			return nil, nil, err
		}
	}
	if c.Values != nil {
		inline, err := render.InlineValues(c.Values.Raw, ns, env, src.Commit, r.preview().Host(ns))
		if err != nil {
			return nil, nil, err
		}
		vals = render.MergeValues(vals, inline)
	}
	return files, vals, nil
}

// archives keeps a nil *ArchiveClient a nil interface, so Resolve reports
// "not configured" instead of calling a method on nil.
func archives(a *github.ArchiveClient) resolve.Archives {
	if a == nil {
		return nil
	}
	return a
}

// fetchFailure turns a fetch error into a condition, a metric and the result
// to return: terminal for faults a retry cannot fix (unless the commit came from a moving source, see chartFault), delayed for rate limits,
// retried with backoff for everything else.
func (r *EnvironmentReconciler) fetchFailure(env *v1.Environment, component string, err error, moving bool) (ctrl.Result, error) {
	var se *github.StatusError
	isStatus := errors.As(err, &se)
	msg := fmt.Sprintf("component %q: %v", component, err)
	var reason string
	switch {
	case errors.Is(err, github.ErrInvalid), errors.Is(err, github.ErrInvalidRef), errors.Is(err, github.ErrNoChart), isStatus && se.Code == 404:
		reason = ReasonChartNotFound
	case errors.Is(err, github.ErrBadArchive), errors.Is(err, render.ErrLayer):
		reason = ReasonChartRejected
	case isStatus && se.RateLimited:
		stop(env, CondDeployed, metav1.ConditionFalse, v1.ReasonRateLimited, msg)
		failed("RateLimited")
		return ctrl.Result{RequeueAfter: max(se.RetryAfter, systemRetry)}, nil
	case isStatus && (se.Code == 401 || se.Code == 403):
		reason = ReasonFetchUnauthorized
	default:
		stop(env, CondDeployed, metav1.ConditionFalse, ReasonFetchFailed, msg)
		failed("FetchFailed")
		return ctrl.Result{}, fmt.Errorf("fetch chart %q: %w", component, err)
	}
	stop(env, CondDeployed, metav1.ConditionFalse, reason, msg)
	failed(reason)
	return chartFault(moving, errors.New(msg))
}

// moving reports whether the component's commit came from a moving source (a
// ref, a pull request or the System's default ref) rather than a commit pin.
func moving(env *v1.Environment, component string) bool {
	return env.Spec.Components[component].Commit == ""
}

// chartFault is the result for a fault in the chart at its commit. On a pinned
// commit nothing can change it, so it is terminal; on a moving source a fix
// pushed to the branch is picked up by the next resolve, so it is polled.
func chartFault(moving bool, err error) (ctrl.Result, error) {
	if moving {
		return ctrl.Result{RequeueAfter: refRetry}, nil
	}
	return ctrl.Result{}, reconcile.TerminalError(err)
}

// inventoryDeployments reads, uncached, every Deployment in the applied
// inventory. Missing ones are reported by name.
func (r *EnvironmentReconciler) inventoryDeployments(ctx context.Context, env *v1.Environment) (deploys []*appsv1.Deployment, missing []string, err error) {
	if env.Status.Namespace == "" {
		return nil, nil, nil
	}
	for _, ref := range env.Status.Inventory {
		if ref.Group != "apps" || ref.Kind != "Deployment" {
			continue
		}
		var d appsv1.Deployment
		switch err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: env.Status.Namespace, Name: ref.Name}, &d); {
		case apierrors.IsNotFound(err):
			missing = append(missing, ref.Name)
		case err != nil:
			return nil, nil, fmt.Errorf("get deployment %q: %w", ref.Name, err)
		default:
			deploys = append(deploys, &d)
		}
	}
	return deploys, missing, nil
}

// missingCRD reports whether err refuses an object of a custom kind whose CRD is not installed.
func missingCRD(custom map[string]render.CustomKind, err error) bool {
	var ve *render.ViolationsError
	if !errors.As(err, &ve) {
		return false
	}
	return slices.ContainsFunc(ve.Violations, func(v render.Violation) bool {
		return custom[v.Kind].Missing
	})
}

// customInput is the render input for the policy's custom kinds, each marked
// unusable when the cluster does not serve it or it is cluster-scoped.
func (r *EnvironmentReconciler) customInput(policy policyDecision) (map[string]render.CustomKind, error) {
	if len(policy.Custom) == 0 {
		return nil, nil
	}
	out := make(map[string]render.CustomKind, len(policy.Custom))
	for _, c := range policy.Custom {
		k := c.Render
		m, err := r.RESTMapper.RESTMapping(c.GVK.GroupKind(), c.GVK.Version)
		switch {
		case meta.IsNoMatchError(err):
			k.Unusable = c.Key + " is not served by this cluster (is its CRD installed?)"
			k.Missing = true
		case err != nil:
			return nil, fmt.Errorf("map custom kind %s: %w", c.Key, err)
		case m.Scope.Name() == meta.RESTScopeNameRoot:
			k.Unusable = c.Key + " is cluster-scoped; only namespaced custom kinds can be allowed"
		}
		out[c.Key] = k
	}
	return out, nil
}

// readiness sets Ready from the Deployments in the applied inventory and the
// objects of every custom kind the policy allows (a kind without a ready expression uses the default check).
func (r *EnvironmentReconciler) readiness(ctx context.Context, env *v1.Environment, policy policyDecision) (ctrl.Result, error) {
	defer phase("readiness")()
	deploys, missing, err := r.inventoryDeployments(ctx, env)
	if err != nil {
		failed("ListDeployments")
		return ctrl.Result{}, err
	}
	var waiting []string
	for _, m := range missing {
		waiting = append(waiting, m+" (missing)")
	}
	for _, d := range deploys {
		if reason := notAvailable(d); reason != "" {
			waiting = append(waiting, d.Name+" ("+reason+")")
		}
	}
	checks := make(map[schema.GroupKind]*render.ReadyCheck, len(policy.Custom))
	for _, c := range policy.Custom {
		checks[c.GVK.GroupKind()] = c.Ready
	}
	for _, ref := range env.Status.Inventory {
		check, ok := checks[schema.GroupKind{Group: ref.Group, Kind: ref.Kind}]
		if !ok || !v1.IsCustomGroup(ref.Group) {
			continue
		}
		w, err := r.customWaiting(ctx, env, ref, check)
		if err != nil {
			msg := "reading " + ref.Kind + "/" + ref.Name + " failed (details in the manager log)"
			if apierrors.IsForbidden(err) {
				msg = "reading " + ref.Kind + "/" + ref.Name + " failed: " + err.Error()
			}
			setCond(env, CondReady, metav1.ConditionUnknown, ReasonReadFailed, msg)
			failed("CustomGet")
			return ctrl.Result{}, err
		}
		if w != "" {
			waiting = append(waiting, w)
		}
	}
	if len(waiting) > 0 {
		slices.Sort(waiting)
		setCond(env, CondReady, metav1.ConditionFalse, ReasonWorkloadsNotAvailable, "waiting for: "+strings.Join(waiting, ", "))
		return ctrl.Result{RequeueAfter: cmp.Or(r.RequeueAfter, defaultPoll)}, nil
	}
	setCond(env, CondReady, metav1.ConditionTrue, ReasonReady, "all workloads are available")
	return ctrl.Result{RequeueAfter: jitter(cmp.Or(r.ReadyRequeueAfter, defaultReadyPoll))}, nil
}

// customWaiting reads the custom object ref through the apply identity (the
// manager has no access to arbitrary kinds) and says why it is not ready, or "".
func (r *EnvironmentReconciler) customWaiting(ctx context.Context, env *v1.Environment, ref v1.InventoryRef, check *render.ReadyCheck) (string, error) {
	c, err := r.Applier.ImpersonatedClient(env, env.Status.Namespace)
	if err != nil {
		return "", err
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: ref.Group, Version: ref.Version, Kind: ref.Kind})
	name := ref.Kind + "/" + ref.Name
	switch err := c.Get(ctx, client.ObjectKey{Namespace: env.Status.Namespace, Name: ref.Name}, obj); {
	case meta.IsNoMatchError(err):
		return name + " (kind not served)", nil
	case apierrors.IsNotFound(err):
		return name + " (missing)", nil
	case err != nil:
		return "", fmt.Errorf("get %s: %w", name, err)
	}
	switch ok, err := check.Ready(obj.Object); {
	case err != nil:
		return name + " (ready check failed: " + err.Error() + ")", nil
	case !ok:
		return name + " (not ready)", nil
	}
	return "", nil
}

// notAvailable returns why d is not Available, or "" if it is.
func notAvailable(d *appsv1.Deployment) string {
	if d.Status.ObservedGeneration < d.Generation {
		return "spec not yet observed"
	}
	for _, c := range d.Status.Conditions {
		if c.Type == appsv1.DeploymentProgressing && c.Reason == "ProgressDeadlineExceeded" {
			return "ProgressDeadlineExceeded: " + c.Message
		}
	}
	for _, c := range d.Status.Conditions {
		if c.Type == appsv1.DeploymentAvailable && c.Status == corev1.ConditionTrue {
			return ""
		}
	}
	return "not Available"
}

// pruneRevisions keeps at most KeepRevisions Revisions owned by env, always
// including the applied and desired ones.
func (r *EnvironmentReconciler) pruneRevisions(ctx context.Context, env *v1.Environment) error {
	var list v1.EnvironmentRevisionList
	if err := r.List(ctx, &list, client.InNamespace(env.Namespace)); err != nil {
		return fmt.Errorf("list revisions: %w", err)
	}
	var owned []v1.EnvironmentRevision
	for _, rev := range list.Items {
		if metav1.IsControlledBy(&rev, env) {
			owned = append(owned, rev)
		}
	}
	var errs []error
	for _, name := range revisionsToDelete(owned, KeepRevisions, env.Status.AppliedRevision, env.Status.DesiredRevision) {
		rev := &v1.EnvironmentRevision{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace}}
		errs = append(errs, client.IgnoreNotFound(r.Delete(ctx, rev)))
	}
	return errors.Join(errs...)
}

// revisionsToDelete returns the names to delete so that at most keep remain:
// protected revisions always stay, and the highest-sequence others fill the rest.
func revisionsToDelete(revs []v1.EnvironmentRevision, keep int, protected ...string) []string {
	slices.SortFunc(revs, func(a, b v1.EnvironmentRevision) int {
		if c := sequence(&b) - sequence(&a); c != 0 {
			return c
		}
		if c := b.CreationTimestamp.Compare(a.CreationTimestamp.Time); c != 0 {
			return c
		}
		return strings.Compare(b.Name, a.Name)
	})
	room := keep
	for _, rev := range revs {
		if slices.Contains(protected, rev.Name) {
			room--
		}
	}
	var del []string
	for _, rev := range revs {
		switch {
		case slices.Contains(protected, rev.Name):
		case room > 0:
			room--
		default:
			del = append(del, rev.Name)
		}
	}
	return del
}

// teardown deletes the workload namespace, then releases the finalizer once
// the namespace is gone or terminating. With the orphan annotation it leaves
// everything in place and records what it left.
func (r *EnvironmentReconciler) teardown(ctx context.Context, env *v1.Environment) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(env, Finalizer) {
		return ctrl.Result{}, nil
	}
	defer phase("teardown")()
	name := apply.NamespaceName(env.UID, env.Name)

	if env.Annotations[AnnotationOrphan] == "true" {
		orphaned := []string{"Namespace/" + name, "ClusterRoleBinding/" + name + "-ceiling (if any)", "ClusterRoleBinding/" + name + "-rbac-writer (if any)"}
		for _, ref := range env.Status.Inventory {
			orphaned = append(orphaned, ref.Kind+"/"+ref.Name)
		}
		orphaned = append(orphaned, r.existingDependencies(ctx, env)...)
		r.event(env, corev1.EventTypeWarning, ReasonOrphaned, "left in place (orphan-on-delete): "+strings.Join(orphaned, ", "))
		return r.release(ctx, env)
	}

	// Dependencies live outside the workload namespace, where nothing garbage
	// collects them, so they go first. The namespace (and its pods' sessions)
	// stays until they are gone.
	if done, res, err := r.deprovision(ctx, env); !done {
		return res, err
	}
	// Namespace deletion does not remove cluster-scoped objects.
	if err := r.Applier.DeleteClusterObjects(ctx, env, env.Status.Inventory); err != nil {
		failed("ClusterRBACDelete")
		r.log().Error("delete cluster-scoped objects", "environment", env.Name, "err", err)
		msg := "deleting the environment's cluster-scoped RBAC failed (details in the manager log)"
		r.setDeprovisioned(ctx, env, ReasonTeardownFailed, msg)
		r.event(env, corev1.EventTypeWarning, ReasonTeardownFailed, msg)
		return ctrl.Result{}, fmt.Errorf("delete cluster-scoped objects: %w", err)
	}

	var ns corev1.Namespace
	err := r.APIReader.Get(ctx, types.NamespacedName{Name: name}, &ns)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		failed("NamespaceGet")
		return ctrl.Result{}, fmt.Errorf("get namespace: %w", err)
	case ns.Labels[apply.LabelEnvUID] != string(env.UID):
		// Not ours: never delete a namespace we did not create.
		failed("ForeignNamespace")
		r.event(env, corev1.EventTypeWarning, ReasonForeignNamespace, fmt.Sprintf("namespace %q is not owned by this environment; left in place", name))
		r.log().Warn("namespace is not owned by this environment; leaving it", "namespace", name, "environment", env.Name)
	case ns.DeletionTimestamp.IsZero():
		if err := r.Delete(ctx, &ns, client.Preconditions{UID: &ns.UID}); client.IgnoreNotFound(err) != nil {
			failed("NamespaceDelete")
			return ctrl.Result{}, fmt.Errorf("delete namespace: %w", err)
		}
	}
	// Re-read: the namespace controller finishes asynchronously (and does not exist in envtest).
	err = r.APIReader.Get(ctx, types.NamespacedName{Name: name}, &ns)
	switch {
	case err != nil && !apierrors.IsNotFound(err):
		failed("NamespaceGet")
		return ctrl.Result{}, fmt.Errorf("get namespace: %w", err)
	case err == nil && ns.DeletionTimestamp.IsZero() && ns.Labels[apply.LabelEnvUID] == string(env.UID):
		return ctrl.Result{RequeueAfter: cmp.Or(r.RequeueAfter, defaultPoll)}, nil
	}
	return r.release(ctx, env)
}

func (r *EnvironmentReconciler) release(ctx context.Context, env *v1.Environment) (ctrl.Result, error) {
	r.Applier.Forget(client.ObjectKeyFromObject(env))
	before := env.DeepCopy()
	controllerutil.RemoveFinalizer(env, Finalizer)
	if err := r.Patch(ctx, env, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); client.IgnoreNotFound(err) != nil {
		failed("Finalizer")
		return ctrl.Result{}, fmt.Errorf("remove finalizer: %w", err)
	}
	return ctrl.Result{}, nil
}

// ensureGrants converges the apply identity's grants on the policy, recording
// a failure as Deployed=False. A grant binding that belongs to someone else is
// a conflict a person has to resolve: polled, not retried hot.
func (r *EnvironmentReconciler) ensureGrants(ctx context.Context, env *v1.Environment, ns string, policy policyDecision) (ctrl.Result, error) {
	err := r.Applier.EnsureGrants(ctx, env, ns, apply.GrantsFor(policy.Kinds, len(policy.Custom) > 0, policy.Ceiling))
	switch {
	case err == nil:
		return ctrl.Result{}, nil
	case errors.Is(err, apply.ErrClusterObjectConflict):
		r.log().Error("grant binding belongs to someone else", "environment", env.Name, "namespace", ns, "err", err)
		stop(env, CondDeployed, metav1.ConditionFalse, ReasonClusterObjectConflict, err.Error())
		failed("ClusterObjectConflict")
		return ctrl.Result{RequeueAfter: pruneRetry}, nil
	}
	r.log().Error("converge ChartPolicy grants", "environment", env.Name, "namespace", ns, "err", err)
	stop(env, CondDeployed, metav1.ConditionFalse, ReasonGrantsFailed, "granting the ChartPolicy's access failed (details in the manager log)")
	failed("GrantsFailed")
	return ctrl.Result{}, fmt.Errorf("ensure grants: %w", err)
}

// forbiddenMessage says which object the API server refused, when it is known.
func forbiddenMessage(err error) string {
	var oe *apply.ObjectError
	if errors.As(err, &oe) {
		return fmt.Sprintf("the API server refused %s %q: it exceeds what the environment may grant (the ChartPolicy ceiling): %v", oe.Kind, oe.Name, oe.Err)
	}
	return "the API server refused the apply: " + err.Error()
}

// revokeKinds deletes the applied RBAC and custom objects of kinds the policy no longer
// allows, and says so in a Warning Event. It reports whether any went.
func (r *EnvironmentReconciler) revokeKinds(ctx context.Context, env *v1.Environment, ns string, policy policyDecision) (bool, error) {
	gone, rest, err := r.Applier.RevokeKinds(ctx, env, ns, env.Status.Inventory, policy.Kinds, policy.customGroupKinds(), policy.Bindable)
	if len(gone) > 0 { // deleted even if a later lookup failed: record and announce them
		names := make([]string, len(gone))
		for i, g := range gone {
			names[i] = g.Kind + "/" + g.Name
		}
		env.Status.Inventory = rest
		r.event(env, corev1.EventTypeWarning, ReasonPolicyRevoked, "deleted because no ChartPolicy allows them any more: "+strings.Join(names, ", "))
	}
	if err != nil {
		r.log().Error("revoke objects the ChartPolicy no longer allows", "environment", env.Name, "err", err)
		msg := "deleting objects the ChartPolicy no longer allows failed (details in the manager log)"
		if apierrors.IsForbidden(err) {
			msg = "deleting objects the ChartPolicy no longer allows failed: " + err.Error()
		}
		stop(env, CondDeployed, metav1.ConditionFalse, ReasonGrantsFailed, msg)
		failed("PolicyRevoke")
		return len(gone) > 0, fmt.Errorf("revoke: %w", err)
	}
	return len(gone) > 0, nil
}

// ceilingForbidden reports whether err is the API server refusing an RBAC or
// custom-kind object: both are bounded by the ChartPolicy ceiling.
func ceilingForbidden(err error) bool {
	var oe *apply.ObjectError
	if !errors.As(err, &oe) || !apierrors.IsForbidden(err) {
		return false
	}
	_, ok := apply.RBACKind(v1.InventoryRef{Group: oe.Group, Kind: oe.Kind})
	return ok || v1.IsCustomGroup(oe.Group)
}
