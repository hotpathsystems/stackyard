package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/hotpathsystems/stackyard/internal/apply"
)

const (
	previewPolicy = "stackyard-preview-ingress"
	previewLabel  = "0123456789abcdef"
	previewDomain = "preview.test"
)

// The preview Ingress policy is the backstop for the render validator: it holds
// for every identity, so it is exercised here with the admin client.
// installPreviewPolicy installs config/policy/preview-ingress-vap.yaml (it
// stays for the rest of the run) and the stackyard-system namespace its
// ConfigMap lives in.
func installPreviewPolicy(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "policy", "preview-ingress-vap.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range strings.Split(string(raw), "\n---\n") {
		u := &unstructured.Unstructured{}
		if err := yaml.UnmarshalStrict([]byte(d), &u.Object); err != nil {
			t.Fatal(err)
		}
		if err := k8s.Create(ctx, u); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
	}
	if err := k8s.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "stackyard-system"}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
}

func TestPreviewIngressPolicy(t *testing.T) {
	needEnv(t)
	ctx := t.Context()
	installPreviewPolicy(t)
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "stackyard-preview", Namespace: "stackyard-system"},
		Data:       map[string]string{"domain": previewDomain, "ingressClass": "nginx", "ingressAnnotations": "cert-manager.io/cluster-issuer,example.com/other"},
	}
	if err := k8s.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx, cm) })

	envNS := func(labels map[string]string) string {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "sy-preview-", Labels: labels}}
		if err := k8s.Create(ctx, ns); err != nil {
			t.Fatal(err)
		}
		return ns.Name
	}
	ns := envNS(map[string]string{apply.LabelEnvUID: "u1", "stackyard.dev/preview-label": previewLabel})
	host := previewLabel + "." + previewDomain
	ing := func(ns string, mutate func(*networkingv1.Ingress)) *networkingv1.Ingress {
		i := &networkingv1.Ingress{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "ing-", Namespace: ns},
			Spec: networkingv1.IngressSpec{
				IngressClassName: ptr.To("nginx"),
				TLS:              []networkingv1.IngressTLS{{Hosts: []string{host}}},
				Rules: []networkingv1.IngressRule{{Host: host, IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
					Paths: []networkingv1.HTTPIngressPath{{
						Path: "/", PathType: ptr.To(networkingv1.PathTypePrefix),
						Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: "api", Port: networkingv1.ServiceBackendPort{Number: 80}}},
					}},
				}}}},
			},
		}
		if mutate != nil {
			mutate(i)
		}
		return i
	}
	deniedByPolicy := func(err error) bool { return err != nil && strings.Contains(err.Error(), previewPolicy) }
	waitFor(t, "the preview policy to take effect", func() bool {
		return deniedByPolicy(k8s.Create(ctx, ing(ns, func(i *networkingv1.Ingress) { i.Spec.Rules[0].Host = "probe.example.com" })))
	})

	ok := ing(ns, func(i *networkingv1.Ingress) {
		i.Annotations = map[string]string{"cert-manager.io/cluster-issuer": "letsencrypt"}
	})
	if err := k8s.Create(ctx, ok); err != nil {
		t.Fatalf("the preview host with an allowlisted annotation must be allowed: %v", err)
	}

	path := func(f func(*networkingv1.HTTPIngressPath)) func(*networkingv1.Ingress) {
		return func(i *networkingv1.Ingress) { f(&i.Spec.Rules[0].HTTP.Paths[0]) }
	}
	hostIs := func(h string) func(*networkingv1.Ingress) {
		return func(i *networkingv1.Ingress) { i.Spec.Rules[0].Host = h }
	}
	tlsIs := func(h string) func(*networkingv1.Ingress) {
		return func(i *networkingv1.Ingress) { i.Spec.TLS[0].Hosts = []string{h} }
	}
	setCM := func(k, v string) {
		t.Helper()
		cm.Data[k] = v
		if err := k8s.Update(ctx, cm); err != nil {
			t.Fatal(err)
		}
	}
	denied := map[string]func(*networkingv1.Ingress){
		"foreign host":          hostIs("evil.example.com"),
		"another env's host":    hostIs("fedcba9876543210." + previewDomain),
		"host as a prefix":      hostIs(host + ".evil.com"),
		"subdomain of the host": hostIs("a." + host),
		"bare domain":           hostIs(previewDomain),
		"no host (catch-all)":   hostIs(""),
		"wrong class":           func(i *networkingv1.Ingress) { i.Spec.IngressClassName = ptr.To("traefik") },
		"no class":              func(i *networkingv1.Ingress) { i.Spec.IngressClassName = nil },
		"tls for another host":  tlsIs("evil.example.com"),
		"implementation paths": path(func(p *networkingv1.HTTPIngressPath) {
			p.PathType = ptr.To(networkingv1.PathTypeImplementationSpecific)
		}),
		"path with a semicolon": path(func(p *networkingv1.HTTPIngressPath) { p.Path = "/x;y" }),
		"snippet annotation": func(i *networkingv1.Ingress) {
			i.Annotations = map[string]string{"nginx.ingress.kubernetes.io/server-snippet": "x"}
		},
		"legacy class annotation": func(i *networkingv1.Ingress) {
			i.Annotations = map[string]string{"kubernetes.io/ingress.class": "nginx"}
		},
		"default backend": func(i *networkingv1.Ingress) {
			i.Spec.DefaultBackend = &networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: "api", Port: networkingv1.ServiceBackendPort{Number: 80}}}
		},
		"resource backend": path(func(p *networkingv1.HTTPIngressPath) {
			p.Backend = networkingv1.IngressBackend{Resource: &corev1.TypedLocalObjectReference{APIGroup: ptr.To("example.com"), Kind: "Bucket", Name: "b"}}
		}),
		// (No rules and no defaultBackend is refused by the apiserver itself.)
	}
	for name, mutate := range denied {
		if err := k8s.Create(ctx, ing(ns, mutate)); !deniedByPolicy(err) {
			t.Errorf("%s: err = %v, want denied by %s", name, err, previewPolicy)
		}
	}

	// UPDATE is judged too: an admitted Ingress cannot be moved to another host.
	moved := ok.DeepCopy()
	moved.Spec.Rules[0].Host = "evil.example.com"
	moved.Spec.TLS = nil
	if err := k8s.Update(ctx, moved); !deniedByPolicy(err) {
		t.Errorf("update to a foreign host: err = %v, want denied", err)
	}

	// A namespace without the manager's label gets nothing, even the right-looking host.
	unlabelled := envNS(map[string]string{apply.LabelEnvUID: "u2"})
	if err := k8s.Create(ctx, ing(unlabelled, nil)); !deniedByPolicy(err) {
		t.Errorf("env namespace without preview-label: err = %v, want denied", err)
	}
	// Namespaces that are not an environment's are none of this policy's business.
	if err := k8s.Create(ctx, ing(newNS(t), hostIs("anything.example.com"))); err != nil {
		t.Errorf("non-environment namespace: %v, want allowed", err)
	}

	// subdomains "true" also admits exactly one DNS label in front of the host
	// (Agones-style per-GameServer Ingresses); anything else stays refused.
	setCM("subdomains", "true")
	sub := func(h string) func(*networkingv1.Ingress) {
		return func(i *networkingv1.Ingress) { hostIs(h)(i); tlsIs(h)(i) }
	}
	waitFor(t, "subdomains to take effect", func() bool { return k8s.Create(ctx, ing(ns, sub("gs-1."+host))) == nil })
	// Stranded by turning subdomains off below: it carries a controller finalizer (GKE Ingress does).
	stranded := ing(ns, sub("gs-keep."+host))
	stranded.Finalizers = []string{"example.com/ingress-controller"}
	if err := k8s.Create(ctx, stranded); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*networkingv1.Ingress){
		"the host itself":  nil,
		"63-char label":    sub(strings.Repeat("a", 63) + "." + host),
		"tls on the label": tlsIs("gs-2." + host),
	} {
		if err := k8s.Create(ctx, ing(ns, mutate)); err != nil {
			t.Errorf("subdomains on, %s: %v, want allowed", name, err)
		}
	}
	for name, mutate := range map[string]func(*networkingv1.Ingress){
		"two labels":                 hostIs("a.b." + host),
		"wildcard":                   hostIs("*." + host),
		"no dot (suffix trick)":      hostIs("evil" + host),
		"64-char label":              hostIs(strings.Repeat("a", 64) + "." + host),
		"another env's host":         hostIs("fedcba9876543210." + previewDomain),
		"under another env's host":   hostIs("gs.fedcba9876543210." + previewDomain),
		"host as a prefix":           hostIs("gs." + host + ".evil.com"),
		"bare domain":                hostIs(previewDomain),
		"tls two labels":             tlsIs("a.b." + host),
		"tls wildcard":               tlsIs("*." + host),
		"label on a foreign host":    hostIs("gs.evil.example.com"),
		"prefix form, prefixes off":  hostIs("gs-" + host),
		"wrong class on a subdomain": func(i *networkingv1.Ingress) { sub("gs." + host)(i); i.Spec.IngressClassName = ptr.To("traefik") },
	} {
		if err := k8s.Create(ctx, ing(ns, mutate)); !deniedByPolicy(err) {
			t.Errorf("subdomains on, %s: err = %v, want denied by %s", name, err, previewPolicy)
		}
	}
	// The apiserver's own host validation refuses these before the policy runs;
	// the render tests cover them against the same regex.
	for _, h := range []string{"GS." + host, "." + host, "-gs." + host} {
		if err := k8s.Create(ctx, ing(ns, hostIs(h))); err == nil {
			t.Errorf("subdomains on, host %q: allowed, want refused", h)
		}
	}
	// Any other value is off.
	setCM("subdomains", "True")
	waitFor(t, "a non-\"true\" subdomains to refuse", func() bool { return deniedByPolicy(k8s.Create(ctx, ing(ns, sub("gs-1."+host)))) })

	// subdomains off, prefixes "true": <p>-<label>.<domain> is admitted (covered by a
	// *.<domain> wildcard); the dot form and anything not anchored to this label is not.
	setCM("subdomains", "false")
	setCM("prefixes", "true")
	pfx := func(h string) func(*networkingv1.Ingress) {
		return func(i *networkingv1.Ingress) { hostIs(h)(i); tlsIs(h)(i) }
	}
	waitFor(t, "prefixes to take effect", func() bool { return k8s.Create(ctx, ing(ns, pfx("gs-1-"+host))) == nil })
	label := strings.TrimSuffix(host, "."+previewDomain)
	for name, mutate := range map[string]func(*networkingv1.Ingress){
		"63-char first label": pfx(strings.Repeat("a", 63-len(label)-1) + "-" + host),
		"tls on a prefix":     tlsIs("gs-2-" + host),
		"hyphenated prefix":   pfx("gs-1-a-" + host),
		"the host itself":     nil,
	} {
		if err := k8s.Create(ctx, ing(ns, mutate)); err != nil {
			t.Errorf("prefixes on, %s: %v, want allowed", name, err)
		}
	}
	for name, mutate := range map[string]func(*networkingv1.Ingress){
		"64-char first label":       hostIs(strings.Repeat("a", 64-len(label)-1) + "-" + host),
		"dot in the prefix":         hostIs("a.b-" + host),
		"subdomain form":            hostIs("gs." + host),
		"prefix on a subdomain":     hostIs("a.gs-" + host),
		"another env's label":       hostIs("gs-fedcba9876543210." + previewDomain),
		"label suffix trick":        hostIs("gs-x" + host),
		"host as a prefix":          hostIs("gs-" + host + ".evil.com"),
		"label on a foreign domain": hostIs("gs-" + label + ".evil.example.com"),
		"tls dot in the prefix":     tlsIs("a.b-" + host),
		"tls another env's label":   tlsIs("gs-fedcba9876543210." + previewDomain),
	} {
		if err := k8s.Create(ctx, ing(ns, mutate)); !deniedByPolicy(err) {
			t.Errorf("prefixes on, %s: err = %v, want denied by %s", name, err, previewPolicy)
		}
	}
	// The apiserver's own host validation refuses these before the policy runs
	// (the render tests cover them against the same regex): an uppercase or empty
	// prefix, and a wildcard in place of the prefix.
	for _, h := range []string{"GS-" + host, "-" + host, "*-" + host} {
		if err := k8s.Create(ctx, ing(ns, hostIs(h))); err == nil {
			t.Errorf("prefixes on, host %q: allowed, want refused", h)
		}
	}
	// Both on: either form is admitted, independently.
	setCM("subdomains", "true")
	waitFor(t, "subdomains alongside prefixes", func() bool { return k8s.Create(ctx, ing(ns, sub("gs-3."+host))) == nil })
	if err := k8s.Create(ctx, ing(ns, pfx("gs-4-"+host))); err != nil {
		t.Errorf("both on, prefix: %v, want allowed", err)
	}
	// Any other value is off.
	setCM("prefixes", "True")
	waitFor(t, "a non-\"true\" prefixes to refuse", func() bool { return deniedByPolicy(k8s.Create(ctx, ing(ns, pfx("gs-5-"+host)))) })
	// Back to both off, as the stranded-Ingress checks below expect.
	setCM("subdomains", "True")
	waitFor(t, "subdomains off again", func() bool { return deniedByPolicy(k8s.Create(ctx, ing(ns, sub("gs-6."+host)))) })

	// The now-nonconforming Ingress can still be labelled, deleted and have its
	// finalizer removed (UPDATEs that change neither spec nor annotations), so
	// teardown does not hang; changing what the fence checks is still judged.
	stranded.Labels = map[string]string{"touched": "yes"}
	if err := k8s.Update(ctx, stranded); err != nil {
		t.Errorf("label-only update of a stranded Ingress: %v, want allowed", err)
	}
	respec := stranded.DeepCopy()
	respec.Spec.Rules[0].HTTP.Paths[0].Path = "/other"
	if err := k8s.Update(ctx, respec); !deniedByPolicy(err) {
		t.Errorf("spec update of a stranded Ingress: err = %v, want denied by %s", err, previewPolicy)
	}
	reannotate := stranded.DeepCopy()
	reannotate.Annotations = map[string]string{"cert-manager.io/cluster-issuer": "letsencrypt"}
	if err := k8s.Update(ctx, reannotate); !deniedByPolicy(err) {
		t.Errorf("annotation update of a stranded Ingress: err = %v, want denied by %s", err, previewPolicy)
	}
	if err := k8s.Delete(ctx, stranded); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(stranded), stranded); err != nil {
		t.Fatal(err)
	}
	stranded.Finalizers = nil
	if err := k8s.Update(ctx, stranded); err != nil {
		t.Errorf("finalizer removal from a stranded Ingress: %v, want allowed", err)
	}

	// A key pinned to exact values (newline-separated key=value lines; the values
	// hold commas). Only those values pass, after trimming surrounding whitespace
	// (a YAML block scalar ends in a newline); the key stays refused bare.
	const mw = "traefik.ingress.kubernetes.io/router.middlewares"
	const chain = "ns-cors@kubernetescrd,ns-a@kubernetescrd"
	withMW := func(v string) func(*networkingv1.Ingress) {
		return func(i *networkingv1.Ingress) { i.Annotations = map[string]string{mw: v} }
	}
	setCM("ingressAnnotationValues", mw+"="+chain+"\n"+mw+"=ns-cors@kubernetescrd,ns-b@kubernetescrd")
	waitFor(t, "a pinned annotation value to take effect", func() bool { return k8s.Create(ctx, ing(ns, withMW(chain))) == nil })
	for _, v := range []string{"ns-cors@kubernetescrd,ns-b@kubernetescrd", chain + "\n", " \t" + chain + " \n"} {
		if err := k8s.Create(ctx, ing(ns, withMW(v))); err != nil {
			t.Errorf("pinned value %q: %v, want allowed", v, err)
		}
	}
	for name, v := range map[string]string{
		"other value":        "ns-evil@kubernetescrd",
		"one of the chain":   "ns-cors@kubernetescrd",
		"empty":              "",
		"inner whitespace":   "ns-cors@kubernetescrd, ns-a@kubernetescrd",
		"value with a lead":  "x," + chain,
		"two values joined":  chain + "\n" + chain,
		"value as key=value": mw + "=" + chain,
	} {
		if err := k8s.Create(ctx, ing(ns, withMW(v))); !deniedByPolicy(err) {
			t.Errorf("pinned key, %s: err = %v, want denied by %s", name, err, previewPolicy)
		}
	}
	if err := k8s.Create(ctx, ing(ns, func(i *networkingv1.Ingress) { i.Annotations = map[string]string{"example.com/unlisted": chain} })); !deniedByPolicy(err) {
		t.Errorf("another key with a pinned value: err = %v, want denied by %s", err, previewPolicy)
	}
	// Bare allowlisting is unchanged: the key itself, with any value.
	setCM("ingressAnnotations", "cert-manager.io/cluster-issuer,"+mw)
	waitFor(t, "a bare key to take effect", func() bool { return k8s.Create(ctx, ing(ns, withMW("anything"))) == nil })

	// Turning the feature off (empty domain) refuses every Ingress, and so does a missing ConfigMap.
	setCM("domain", "")
	waitFor(t, "an empty domain to refuse the preview host", func() bool { return deniedByPolicy(k8s.Create(ctx, ing(ns, nil))) })
	if err := k8s.Delete(ctx, cm); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a missing ConfigMap to refuse", func() bool { return deniedByPolicy(k8s.Create(ctx, ing(ns, nil))) })
}
