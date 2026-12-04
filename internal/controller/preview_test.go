package controller

import (
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/hotpathsystems/stackyard/internal/apply"
)

// A chart that ships its Ingress only when stackyard gives it a host.
const previewIngressTpl = `{{- if .Values.stackyard.host }}
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata: {name: web}
spec:
  ingressClassName: {{ .Values.stackyard.ingressClass | quote }}
  rules:
    - host: {{ .Values.stackyard.host | quote }}
      http:
        paths:
          - {path: /, pathType: Prefix, backend: {service: {name: web, port: {number: 80}}}}
{{- end }}
`

// previewSettings points the preview Ingress admission policy at domain (class
// nginx) and waits until the policy admits that domain's hosts and refuses others.
func previewSettings(t *testing.T, domain string) {
	t.Helper()
	ctx := t.Context()
	installPreviewPolicy(t)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "stackyard-preview", Namespace: "stackyard-system"}}
	_ = k8s.Delete(ctx, cm)
	cm.Data = map[string]string{"domain": domain, "ingressClass": "nginx", "ingressAnnotations": ""}
	if err := k8s.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx, cm) })

	probe := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "sy-probe-", Labels: map[string]string{apply.LabelEnvUID: "probe", apply.LabelPreview: previewLabel}}}
	if err := k8s.Create(ctx, probe); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx, probe) })
	admits := func(host string) error {
		return k8s.Create(ctx, &networkingv1.Ingress{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "probe-", Namespace: probe.Name},
			Spec: networkingv1.IngressSpec{IngressClassName: ptr.To("nginx"), Rules: []networkingv1.IngressRule{{Host: host,
				IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{{
					Path: "/", PathType: ptr.To(networkingv1.PathTypePrefix),
					Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: "web", Port: networkingv1.ServiceBackendPort{Number: 80}}},
				}}}}}}},
		}, client.DryRunAll)
	}
	waitFor(t, "the preview policy to use domain "+domain, func() bool {
		foreign := admits("probe.example.com")
		return admits(previewLabel+"."+domain) == nil && foreign != nil && strings.Contains(foreign.Error(), previewPolicy)
	})
}

func ingressHost(t *testing.T, ns string) (string, bool) {
	t.Helper()
	var ing networkingv1.Ingress
	err := k8s.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: "web"}, &ing)
	if apierrors.IsNotFound(err) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return ing.Spec.Rules[0].Host, true
}

// The preview host is <sha256(ns)[:16]>.<domain>: the chart gets it, the
// Ingress carries it and status.host reports it. Turning previews on re-renders
// an Environment that is already deployed, a new domain re-points the Ingress,
// and turning previews off removes it.
func TestPreviewIngressLifecycle(t *testing.T) {
	needEnv(t)
	previewSettings(t, "preview.test")
	r, env := fixture(t, chartCommit(previewIngressTpl), nil)

	got, _, _ := reconcileOnce(t, r, env)
	wantCond(t, got, CondDeployed, metav1.ConditionTrue, ReasonApplied)
	ns := got.Status.Namespace
	if _, ok := ingressHost(t, ns); ok || got.Status.Host != "" {
		t.Fatalf("previews off: Ingress exists (%v) or status.host = %q", ok, got.Status.Host)
	}

	r.Applier.Preview = &apply.Preview{Domain: "preview.test", Class: "nginx"}
	got, _, _ = reconcileOnce(t, r, env)
	want := apply.PreviewLabel(ns) + ".preview.test"
	if h, ok := ingressHost(t, ns); got.Status.Host != want || !ok || h != want {
		t.Fatalf("previews on: status.host = %q, Ingress host = %q (exists %v), want %q", got.Status.Host, h, ok, want)
	}

	previewSettings(t, "other.test")
	r.Applier.Preview = &apply.Preview{Domain: "other.test", Class: "nginx"}
	got, _, _ = reconcileOnce(t, r, env)
	want = apply.PreviewLabel(ns) + ".other.test"
	if h, _ := ingressHost(t, ns); got.Status.Host != want || h != want {
		t.Fatalf("after domain change: status.host = %q, Ingress host = %q, want %q", got.Status.Host, h, want)
	}

	r.Applier.Preview = nil
	got, _, _ = reconcileOnce(t, r, env)
	if _, ok := ingressHost(t, ns); ok || got.Status.Host != "" {
		t.Fatalf("previews off: Ingress still there (%v) or status.host = %q", ok, got.Status.Host)
	}
}

// status.host is only a URL when an Ingress was applied.
func TestPreviewHostEmptyWithoutIngress(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	r.Applier.Preview = &apply.Preview{Domain: "preview.test", Class: "nginx"}
	got, _, _ := reconcileOnce(t, r, env)
	wantCond(t, got, CondDeployed, metav1.ConditionTrue, ReasonApplied)
	if got.Status.Host != "" {
		t.Fatalf("status.host = %q for a chart without an Ingress", got.Status.Host)
	}
}

// previewInput carries every fence setting to render; a dropped field makes
// render and admission disagree (e.g. admission allows subdomains, render refuses them).
func TestPreviewInput(t *testing.T) {
	r := &EnvironmentReconciler{Applier: &apply.Applier{Preview: &apply.Preview{
		Domain: "preview.test", Class: "nginx", Annotations: []string{"a.b/c"}, Subdomains: true, Prefixes: true,
	}}}
	got := r.previewInput("ns")
	if got.Host != apply.PreviewLabel("ns")+".preview.test" || got.Class != "nginx" || got.Domain != "preview.test" ||
		!slices.Equal(got.Annotations, []string{"a.b/c"}) || !got.Subdomains || !got.Prefixes {
		t.Errorf("previewInput = %+v", got)
	}
	if off := (&EnvironmentReconciler{}).previewInput("ns"); off.Host != "" || off.Subdomains || off.Prefixes {
		t.Errorf("previews off: previewInput = %+v, want zero", off)
	}
}
