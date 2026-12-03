package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/apply"
)

// markAvailable fakes the Deployment controller: observed and Available.
func markAvailable(t *testing.T, ns, name string) {
	t.Helper()
	var d appsv1.Deployment
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: name}, &d); err != nil {
		t.Fatal(err)
	}
	d.Status.ObservedGeneration = d.Generation
	d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, LastUpdateTime: metav1.Now(), LastTransitionTime: metav1.Now()}}
	if err := k8s.Status().Update(t.Context(), &d); err != nil {
		t.Fatal(err)
	}
}

func TestStopMarksDownstreamUnknown(t *testing.T) {
	env := &v1.Environment{ObjectMeta: metav1.ObjectMeta{Generation: 2}}
	for _, c := range []string{CondResolved, CondDependenciesReady, CondDeployed, CondReady} {
		setCond(env, c, metav1.ConditionTrue, "Fine", "")
	}
	stop(env, CondDependenciesReady, metav1.ConditionFalse, "Broken", "x")
	wantCond(t, env, CondResolved, metav1.ConditionTrue, "Fine")
	wantCond(t, env, CondDependenciesReady, metav1.ConditionFalse, "Broken")
	wantCond(t, env, CondDeployed, metav1.ConditionUnknown, "Blocked")
	wantCond(t, env, CondReady, metav1.ConditionFalse, "Broken")
}

func TestReadiness(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	r.ReadyRequeueAfter = 5 * time.Minute
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	ns := got.Status.Namespace
	// The apiserver has not observed anything yet: not ready, and says why.
	c := wantCond(t, got, CondReady, metav1.ConditionFalse, "WorkloadsNotAvailable")
	if !strings.Contains(c.Message, "alice-web (spec not yet observed)") {
		t.Errorf("message = %q", c.Message)
	}

	// Observed but stuck: the deadline message is surfaced.
	var d appsv1.Deployment
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "alice-web"}, &d); err != nil {
		t.Fatal(err)
	}
	d.Status.ObservedGeneration = d.Generation
	d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded", Message: "ReplicaSet has timed out progressing"}}
	if err := k8s.Status().Update(t.Context(), &d); err != nil {
		t.Fatal(err)
	}
	got, _, _ = reconcileOnce(t, r, env)
	c = wantCond(t, got, CondReady, metav1.ConditionFalse, "WorkloadsNotAvailable")
	if !strings.Contains(c.Message, "ReplicaSet has timed out progressing") {
		t.Errorf("message = %q", c.Message)
	}

	markAvailable(t, ns, "alice-web")
	got, res, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	wantCond(t, got, CondReady, metav1.ConditionTrue, "Ready")
	if res.RequeueAfter < 5*time.Minute || res.RequeueAfter > 5*time.Minute+30*time.Second {
		t.Errorf("RequeueAfter = %v, want the ready resync interval (5m plus up to 10%% jitter)", res.RequeueAfter)
	}
}

func TestMissingDeploymentIsReapplied(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Namespace: got.Status.Namespace, Name: "alice-web"}
	if err := k8s.Delete(t.Context(), &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Get(t.Context(), key, &appsv1.Deployment{}); err != nil {
		t.Errorf("deployment was not re-applied: %v", err)
	}
}

func TestGuardrailsAreRestoredEveryReconcile(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Namespace: got.Status.Namespace, Name: "default-deny"}
	if err := k8s.Delete(t.Context(), &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Get(t.Context(), key, &networkingv1.NetworkPolicy{}); err != nil {
		t.Errorf("default-deny not restored: %v", err)
	}
	var quota corev1.ResourceQuota
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: got.Status.Namespace, Name: "stackyard-quota"}, &quota); err != nil {
		t.Fatal(err)
	}
	for _, name := range []corev1.ResourceName{corev1.ResourceServicesNodePorts, corev1.ResourceServicesLoadBalancers} {
		if q, ok := quota.Spec.Hard[name]; !ok || !q.IsZero() {
			t.Errorf("quota %s = %v, want 0", name, q.String())
		}
	}
	for _, name := range []corev1.ResourceName{corev1.ResourcePersistentVolumeClaims, corev1.ResourceRequestsStorage, corev1.ResourceLimitsCPU, corev1.ResourceLimitsMemory} {
		if _, ok := quota.Spec.Hard[name]; !ok {
			t.Errorf("quota is missing %s", name)
		}
	}
}

func TestNamespaceConflict(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	var cur v1.Environment
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &cur); err != nil {
		t.Fatal(err)
	}
	name := apply.NamespaceName(cur.UID, "alice")
	foreign := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{apply.LabelEnvUID: "someone-else"}}}
	if err := k8s.Create(t.Context(), foreign); err != nil {
		t.Fatal(err)
	}
	got, _, err := reconcileOnce(t, r, env)
	if !isTerminal(err) {
		t.Fatalf("err = %v, want terminal", err)
	}
	wantCond(t, got, CondDeployed, metav1.ConditionFalse, "NamespaceConflict")
	var nsObj corev1.Namespace
	if err := k8s.Get(t.Context(), types.NamespacedName{Name: name}, &nsObj); err != nil {
		t.Fatal(err)
	}
	if nsObj.Labels[apply.LabelEnvUID] != "someone-else" || nsObj.Labels["pod-security.kubernetes.io/enforce"] != "" {
		t.Errorf("foreign namespace was modified: %v", nsObj.Labels)
	}
}

func TestRevisionSequence(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	seqOf := func(e *v1.Environment) int {
		t.Helper()
		var rev v1.EnvironmentRevision
		if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: e.Namespace, Name: e.Status.DesiredRevision}, &rev); err != nil {
			t.Fatal(err)
		}
		n, err := strconv.Atoi(rev.Annotations[AnnotationSequence])
		if err != nil {
			t.Fatalf("revision %s has no sequence: %v", rev.Name, rev.Annotations)
		}
		return n
	}
	pin := func(e *v1.Environment, commit string) *v1.Environment {
		t.Helper()
		e.Spec.Components["web"] = v1.ComponentOverride{Commit: commit, ImageDigest: digest}
		if err := k8s.Update(t.Context(), e); err != nil {
			t.Fatal(err)
		}
		got, _, err := reconcileOnce(t, r, e)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	if n := seqOf(got); n != 1 {
		t.Errorf("first revision sequence = %d, want 1", n)
	}
	got = pin(got, commitSlim)
	if n := seqOf(got); n != 2 {
		t.Errorf("second revision sequence = %d, want 2", n)
	}
	// Going back to the first revision makes it the newest again.
	got = pin(got, commitGood)
	if n := seqOf(got); n != 3 {
		t.Errorf("rolled-back revision sequence = %d, want 3", n)
	}
}

func TestRevisionsToDeleteOrdersBySequence(t *testing.T) {
	mk := func(name string, seq int) v1.EnvironmentRevision {
		// Creation timestamps deliberately disagree with the sequence.
		return v1.EnvironmentRevision{ObjectMeta: metav1.ObjectMeta{
			Name: name, Annotations: map[string]string{AnnotationSequence: strconv.Itoa(seq)},
			CreationTimestamp: metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(-seq) * time.Hour)),
		}}
	}
	revs := []v1.EnvironmentRevision{mk("a", 1), mk("b", 2), mk("c", 3), mk("d", 4)}
	if got := revisionsToDelete(revs, 2); strings.Join(got, ",") != "b,a" {
		t.Errorf("delete = %v, want [b a]", got)
	}
}

func TestPruneOnlyDeletesOwnedObjects(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	ns := got.Status.Namespace
	// A ConfigMap that exists but is not ours, listed in a (tampered) inventory.
	foreign := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "not-ours", Namespace: ns}}
	if err := k8s.Create(t.Context(), foreign); err != nil {
		t.Fatal(err)
	}
	got.Status.Inventory = append(got.Status.Inventory,
		v1.InventoryRef{Version: "v1", Kind: "ConfigMap", Name: "not-ours"},
		v1.InventoryRef{Group: "nosuch.example.com", Version: "v1", Kind: "Widget", Name: "gone"}, // kind not served
	)
	if err := k8s.Status().Update(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	got.Spec.Components["web"] = v1.ComponentOverride{Commit: commitSlim, ImageDigest: digest}
	if err := k8s.Update(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	got, _, err = reconcileOnce(t, r, env)
	if err != nil {
		t.Fatalf("prune must treat an unserved kind as success: %v", err)
	}
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(foreign), &corev1.ConfigMap{}); err != nil {
		t.Errorf("an object without our label was deleted: %v", err)
	}
	if len(got.Status.Inventory) != 2 {
		t.Errorf("inventory = %+v, want Deployment+Job", got.Status.Inventory)
	}
}

func TestTeardownOrphan(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	rec := record.NewFakeRecorder(10)
	r.Recorder = rec
	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	got.Annotations = map[string]string{AnnotationOrphan: "true"}
	if err := k8s.Update(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	var nsObj corev1.Namespace
	if err := k8s.Get(t.Context(), types.NamespacedName{Name: got.Status.Namespace}, &nsObj); err != nil || !nsObj.DeletionTimestamp.IsZero() {
		t.Errorf("namespace must be left alone: err=%v deletionTimestamp=%v", err, nsObj.DeletionTimestamp)
	}
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &v1.Environment{}); !apierrors.IsNotFound(err) {
		t.Errorf("environment should be gone, Get err = %v", err)
	}
	select {
	case ev := <-rec.Events:
		if !strings.Contains(ev, "Orphaned") || !strings.Contains(ev, "Namespace/"+got.Status.Namespace) || !strings.Contains(ev, "Deployment/alice-web") {
			t.Errorf("event = %q", ev)
		}
	default:
		t.Error("no Orphaned event recorded")
	}
}

func TestTeardownLeavesForeignNamespace(t *testing.T) {
	r, env := fixture(t, commitRole, nil)
	rec := record.NewFakeRecorder(10)
	r.Recorder = rec
	if _, _, err := reconcileOnce(t, r, env); !isTerminal(err) {
		t.Fatal(err)
	}
	var cur v1.Environment
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &cur); err != nil {
		t.Fatal(err)
	}
	name := apply.NamespaceName(cur.UID, "alice")
	if err := k8s.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(t.Context(), &cur); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reconcileOnce(t, r, env); err != nil {
		t.Fatal(err)
	}
	var nsObj corev1.Namespace
	if err := k8s.Get(t.Context(), types.NamespacedName{Name: name}, &nsObj); err != nil || !nsObj.DeletionTimestamp.IsZero() {
		t.Errorf("foreign namespace must not be deleted: err=%v", err)
	}
	if ev := <-rec.Events; !strings.Contains(ev, "ForeignNamespace") {
		t.Errorf("event = %q", ev)
	}
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(env), &v1.Environment{}); !apierrors.IsNotFound(err) {
		t.Errorf("finalizer should still be released, Get err = %v", err)
	}
}

// failStatus makes every status patch fail.
type failStatus struct{ client.Client }

func (f failStatus) Status() client.SubResourceWriter { return failWriter{f.Client.Status()} }

type failWriter struct{ client.SubResourceWriter }

func (failWriter) Patch(context.Context, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
	return errors.New("apiserver unavailable")
}

func TestStatusPatchErrorIsNeverTerminal(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	r.Client = untrusted{failStatus{k8s}} // the reconcile's own terminal error (UntrustedNotSupported)
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
	if err == nil || isTerminal(err) || !strings.Contains(err.Error(), "patch status") {
		t.Fatalf("err = %v, want a retryable patch status error (the reconcile's own terminal error must not mask it)", err)
	}
}

// startManager runs a real manager: it exercises the watches, the
// status.namespace index and the event filtering that direct Reconcile calls skip.
func startManager(t *testing.T) (context.Context, *applyCount) {
	t.Helper()
	needEnv(t)
	mgr, err := ctrl.NewManager(testRest, ctrl.Options{
		Scheme:     scheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	counted := &applyCount{Client: mgr.GetClient()}
	r := &EnvironmentReconciler{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Scheme: scheme,
		Charts:  reconciler().Charts,
		Applier: &apply.Applier{Client: counted, Reader: mgr.GetAPIReader(), Config: testRest, Scheme: scheme},
		// Long timers: only the watches can move the environment along.
		RequeueAfter: time.Hour, ReadyRequeueAfter: time.Hour,
	}
	if err := r.SetupWithManager(t.Context(), mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	})
	return ctx, counted
}

func TestManagerDrivesEnvironmentToReady(t *testing.T) {
	ctx, _ := startManager(t)

	// The System appears after the Environment: the System watch must wake it up.
	ns := newNS(t)
	env := &v1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: ns},
		Spec: v1.EnvironmentSpec{SystemName: "shop", Components: map[string]v1.ComponentOverride{
			"web": {Commit: commitGood, ImageDigest: digest},
		}},
	}
	if err := k8s.Create(ctx, env); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "SystemNotFound", func() bool { return condIs(ctx, env, CondResolved, "SystemNotFound") })
	sys := &v1.System{
		ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: ns},
		Spec: v1.SystemSpec{Components: []v1.SystemComponent{{
			Name: "web", Repo: "acme/web", ChartPath: "deploy/chart", Image: "ghcr.io/acme/web", DefaultRef: "main",
		}}},
	}
	if err := k8s.Create(ctx, sys); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "WorkloadsNotAvailable", func() bool { return condIs(ctx, env, CondReady, "WorkloadsNotAvailable") })

	var cur v1.Environment
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(env), &cur); err != nil {
		t.Fatal(err)
	}
	markAvailable(t, cur.Status.Namespace, "alice-web")
	waitFor(t, "Ready", func() bool { return condIs(ctx, env, CondReady, "Ready") })
}

func condIs(ctx context.Context, env *v1.Environment, typ, reason string) bool {
	var cur v1.Environment
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(env), &cur); err != nil {
		return false
	}
	for _, c := range cur.Status.Conditions {
		if c.Type == typ && c.Reason == reason {
			return true
		}
	}
	return false
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// The manager's ServiceAccount can only touch sy-* namespaces; everyone else is unaffected.
func TestManagerScopePolicy(t *testing.T) {
	needEnv(t)
	ctx := t.Context()
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "policy", "manager-scope-vap.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		u := &unstructured.Unstructured{}
		if err := yaml.UnmarshalStrict([]byte(doc), &u.Object); err != nil {
			t.Fatal(err)
		}
		if err := k8s.Create(ctx, u); err != nil {
			t.Fatalf("create %s: %v", u.GetKind(), err)
		}
	}
	const user = "system:serviceaccount:stackyard-system:stackyard-manager"
	crb := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "vap-test-manager-admin"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects: []rbacv1.Subject{
			{Kind: "ServiceAccount", Name: "stackyard-manager", Namespace: "stackyard-system"},
			{Kind: "ServiceAccount", Name: "stackyard-manager", Namespace: "elsewhere"},
		},
	}
	if err := k8s.Create(ctx, crb); err != nil {
		t.Fatal(err)
	}
	cfg := rest.CopyConfig(testRest)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user}
	mgrC, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}

	denied := func(err error) bool { return err != nil && strings.Contains(err.Error(), "may only") }
	// The policy binding activates asynchronously.
	waitFor(t, "policy to deny a non-sy namespace", func() bool {
		err := mgrC.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "not-stackyard-"}})
		return denied(err)
	})

	if err := mgrC.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "sy-vap-unlabelled-"}}); !denied(err) {
		t.Errorf("an unlabelled sy-* namespace: err = %v, want denied", err)
	}
	syNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "sy-vap-", Labels: map[string]string{"stackyard.dev/environment-uid": "u1"}}}
	if err := mgrC.Create(ctx, syNS); err != nil {
		t.Fatalf("labelled sy-* namespace must be allowed: %v", err)
	}
	// Someone else's sy-* namespace (no ownership label) is out of reach.
	foreign := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "sy-vap-foreign-"}}
	if err := k8s.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	if err := mgrC.Delete(ctx, foreign); !denied(err) {
		t.Errorf("deleting an unlabelled sy-* namespace: err = %v, want denied", err)
	}
	// UPDATE: relabelling someone else's sy-* namespace to claim it is refused
	// too, because the label must already be on the existing object.
	claim := foreign.DeepCopy()
	claim.Labels = map[string]string{"stackyard.dev/environment-uid": "u1"}
	if err := mgrC.Update(ctx, claim); !denied(err) {
		t.Errorf("relabelling a foreign sy-* namespace (update): err = %v, want denied", err)
	}
	if err := mgrC.Patch(ctx, claim, client.MergeFrom(foreign.DeepCopy())); !denied(err) {
		t.Errorf("relabelling a foreign sy-* namespace (patch): err = %v, want denied", err)
	}
	var still corev1.Namespace
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(foreign), &still); err != nil || still.Labels["stackyard.dev/environment-uid"] != "" {
		t.Errorf("the foreign namespace was relabelled: %v %v", still.Labels, err)
	}
	// Control: the manager can update a namespace that is already its own.
	own := syNS.DeepCopy()
	own.Labels["extra"] = "ok"
	if err := mgrC.Update(ctx, own); err != nil {
		t.Errorf("updating an own sy-* namespace must be allowed: %v", err)
	}
	if err := mgrC.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{GenerateName: "x-", Namespace: foreign.Name}}); !denied(err) {
		t.Errorf("ServiceAccount in an unlabelled sy-* namespace: err = %v, want denied", err)
	}
	// The policy matches the manager's ServiceAccount name in any namespace.
	otherCfg := rest.CopyConfig(testRest)
	otherCfg.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:elsewhere:stackyard-manager"}
	otherC, err := client.New(otherCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	if err := otherC.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "not-stackyard-"}}); !denied(err) {
		t.Errorf("manager SA from another namespace: err = %v, want denied", err)
	}
	sa := func(ns string) *corev1.ServiceAccount {
		return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{GenerateName: "x-", Namespace: ns}}
	}
	if err := mgrC.Create(ctx, sa(syNS.Name)); err != nil {
		t.Errorf("ServiceAccount in sy-* must be allowed: %v", err)
	}
	if err := mgrC.Create(ctx, sa("default")); !denied(err) {
		t.Errorf("ServiceAccount in default: err = %v, want denied", err)
	}
	rb := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "x-", Namespace: "kube-system"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "cluster-admin"},
	}
	if err := mgrC.Create(ctx, rb); !denied(err) {
		t.Errorf("RoleBinding in kube-system: err = %v, want denied", err)
	}
	victim := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "vap-victim-"}}
	if err := k8s.Create(ctx, victim); err != nil {
		t.Fatal(err)
	}
	if err := mgrC.Delete(ctx, victim); !denied(err) {
		t.Errorf("deleting a non-sy namespace: err = %v, want denied", err)
	}
	// Secrets: only the generated role password Secrets, wherever the manager has been granted access.
	waitFor(t, "policy to deny an arbitrary Secret", func() bool {
		err := mgrC.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "app-credentials", Namespace: "default"}})
		return denied(err)
	})
	pw := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "sy-0123456789ab-password", Namespace: "default"}}
	if err := mgrC.Create(ctx, pw); err != nil {
		t.Errorf("a role password Secret must be allowed: %v", err)
	}
	if err := mgrC.Delete(ctx, pw); err != nil {
		t.Errorf("deleting a role password Secret must be allowed: %v", err)
	}
	for _, name := range []string{"sy-0123456789ab-passwor", "sy-0123456789abc-password", "sy-0123456789zz-password", "shared-pg-superuser"} {
		if err := mgrC.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}); !denied(err) {
			t.Errorf("Secret %q: err = %v, want denied", name, err)
		}
	}
	victim2 := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "someone-elses", Namespace: "default"}}
	if err := k8s.Create(ctx, victim2); err != nil {
		t.Fatal(err)
	}
	if err := mgrC.Delete(ctx, victim2); !denied(err) {
		t.Errorf("deleting an arbitrary Secret: err = %v, want denied", err)
	}
	// Other identities are not matched by the policy.
	if err := k8s.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "admin-ok-"}}); err != nil {
		t.Errorf("non-manager user must be unaffected: %v", err)
	}
}
