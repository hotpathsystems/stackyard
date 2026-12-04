package render

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const previewHost = "0123456789abcdef.preview.example.com"

var (
	previewOn   = PreviewInput{Host: previewHost, Class: "nginx", Annotations: []string{"cert-manager.io/cluster-issuer"}}
	previewSub  = PreviewInput{Host: previewHost, Class: "nginx", Annotations: []string{"cert-manager.io/cluster-issuer"}, Subdomains: true}
	previewPfx  = PreviewInput{Host: previewHost, Class: "nginx", Annotations: []string{"cert-manager.io/cluster-issuer"}, Prefixes: true}
	previewBoth = PreviewInput{Host: previewHost, Class: "nginx", Annotations: []string{"cert-manager.io/cluster-issuer"}, Subdomains: true, Prefixes: true}
)

// ingress is a valid preview Ingress; mut edits its object before validation.
func ingress(mut func(m map[string]any)) *unstructured.Unstructured {
	m := map[string]any{
		"apiVersion": "networking.k8s.io/v1", "kind": "Ingress",
		"metadata": map[string]any{"name": "web"},
		"spec": map[string]any{
			"ingressClassName": "nginx",
			"tls":              []any{map[string]any{"hosts": []any{previewHost}, "secretName": "web-tls"}},
			"rules": []any{map[string]any{"host": previewHost, "http": map[string]any{"paths": []any{
				map[string]any{"path": "/", "pathType": "Prefix", "backend": map[string]any{
					"service": map[string]any{"name": "web", "port": map[string]any{"number": int64(80)}},
				}},
			}}}},
		},
	}
	if mut != nil {
		mut(m)
	}
	return &unstructured.Unstructured{Object: m}
}

func spec(m map[string]any) map[string]any { return m["spec"].(map[string]any) }
func rule0(m map[string]any) map[string]any {
	return spec(m)["rules"].([]any)[0].(map[string]any)
}
func path0(m map[string]any) map[string]any {
	return rule0(m)["http"].(map[string]any)["paths"].([]any)[0].(map[string]any)
}
func annotate(k string) func(map[string]any) {
	return func(m map[string]any) { m["metadata"].(map[string]any)["annotations"] = map[string]any{k: "x"} }
}
func annotateTo(k, v string) func(map[string]any) {
	return func(m map[string]any) { m["metadata"].(map[string]any)["annotations"] = map[string]any{k: v} }
}
func host(h string) func(map[string]any) { return func(m map[string]any) { rule0(m)["host"] = h } }
func path(p string) func(map[string]any) { return func(m map[string]any) { path0(m)["path"] = p } }
func tlsHost(h string) func(map[string]any) {
	return func(m map[string]any) { spec(m)["tls"] = []any{map[string]any{"hosts": []any{h}}} }
}

func TestValidatePreviewIngress(t *testing.T) {
	tests := []struct {
		name string
		in   PreviewInput
		mut  func(map[string]any)
		want Rule // "" = no violations
	}{
		{"valid", previewOn, nil, ""},
		{"exact path", previewOn, func(m map[string]any) { path0(m)["pathType"] = "Exact"; path0(m)["path"] = "/api/v1.0/~x%20y-z_" }, ""},
		{"allowlisted annotation", previewOn, annotate("cert-manager.io/cluster-issuer"), ""},
		{"no tls", previewOn, func(m map[string]any) { delete(spec(m), "tls") }, ""},
		// The controller's default (wildcard) certificate serves it.
		{"tls without secretName", previewOn, func(m map[string]any) { delete(spec(m)["tls"].([]any)[0].(map[string]any), "secretName") }, ""},

		{"feature off", PreviewInput{}, nil, RuleKindNotAllowed},
		{"unconvertible", previewOn, func(m map[string]any) { spec(m)["rules"] = "nope" }, RuleIngressInvalid},
		{"snippet annotation", previewOn, annotate("nginx.ingress.kubernetes.io/server-snippet"), RuleIngressAnnotation},
		{"legacy class annotation", previewOn, annotate("kubernetes.io/ingress.class"), RuleIngressAnnotation},
		{"allowlist is exact, not prefix", previewOn, annotate("cert-manager.io/cluster-issuer-x"), RuleIngressAnnotation},
		{"no class", previewOn, func(m map[string]any) { delete(spec(m), "ingressClassName") }, RuleIngressClass},
		{"other class", previewOn, func(m map[string]any) { spec(m)["ingressClassName"] = "public" }, RuleIngressClass},
		{"default backend", previewOn, func(m map[string]any) {
			spec(m)["defaultBackend"] = map[string]any{"service": map[string]any{"name": "web", "port": map[string]any{"number": int64(80)}}}
		}, RuleIngressDefaultBackend},
		{"no rules", previewOn, func(m map[string]any) { delete(spec(m), "rules") }, RuleIngressHost},
		{"empty host", previewOn, host(""), RuleIngressHost},
		{"sibling host", previewOn, host("x" + previewHost), RuleIngressHost},
		{"host as prefix", previewOn, host(previewHost + ".evil.com"), RuleIngressHost},
		{"wildcard", previewOn, host("*." + previewHost), RuleIngressHost},
		{"subdomain", previewOn, host("sub." + previewHost), RuleIngressHost},
		{"uppercase", previewOn, host(strings.ToUpper(previewHost)), RuleIngressHost},
		{"trailing dot", previewOn, host(previewHost + "."), RuleIngressHost},
		{"other tls host", previewOn, tlsHost("api.example.com"), RuleIngressTLSHost},
		{"tls subdomain", previewOn, tlsHost("sub." + previewHost), RuleIngressTLSHost},
		{"resource backend", previewOn, func(m map[string]any) {
			path0(m)["backend"] = map[string]any{"resource": map[string]any{"apiGroup": "example.com", "kind": "Bucket", "name": "b"}}
		}, RuleIngressBackend},

		// preview.subdomains: one DNS label in front of the preview host, nothing more.
		{"subdomains: one label", previewSub, host("gs-1." + previewHost), ""},
		{"subdomains: one label tls", previewSub, tlsHost("gs-1." + previewHost), ""},
		{"subdomains: the host itself", previewSub, nil, ""},
		{"subdomains: 63-char label", previewSub, host(strings.Repeat("a", 63) + "." + previewHost), ""},
		{"subdomains: two labels", previewSub, host("a.b." + previewHost), RuleIngressHost},
		{"subdomains: wildcard", previewSub, host("*." + previewHost), RuleIngressHost},
		{"subdomains: uppercase label", previewSub, host("GS." + previewHost), RuleIngressHost},
		{"subdomains: empty label", previewSub, host("." + previewHost), RuleIngressHost},
		{"subdomains: no dot (suffix trick)", previewSub, host("evil" + previewHost), RuleIngressHost},
		{"subdomains: leading hyphen", previewSub, host("-gs." + previewHost), RuleIngressHost},
		{"subdomains: 64-char label", previewSub, host(strings.Repeat("a", 64) + "." + previewHost), RuleIngressHost},
		{"subdomains: another env's host", previewSub, host("fedcba9876543210.preview.example.com"), RuleIngressHost},
		{"subdomains: under another env's host", previewSub, host("gs.fedcba9876543210.preview.example.com"), RuleIngressHost},
		{"subdomains: host as prefix", previewSub, host("gs." + previewHost + ".evil.com"), RuleIngressHost},
		{"subdomains: tls two labels", previewSub, tlsHost("a.b." + previewHost), RuleIngressTLSHost},
		{"subdomains: tls wildcard", previewSub, tlsHost("*." + previewHost), RuleIngressTLSHost},

		// preview.prefixes: <p>-<label>.<domain>, covered by a *.<domain> wildcard.
		{"prefixes: one prefix", previewPfx, host("gs-" + previewHost), ""},
		{"prefixes: one prefix tls", previewPfx, tlsHost("gs-" + previewHost), ""},
		{"prefixes: hyphenated prefix", previewPfx, host("gs-1-a-" + previewHost), ""},
		{"prefixes: the host itself", previewPfx, nil, ""},
		{"prefixes: 63-char first label", previewPfx, host(strings.Repeat("a", 63-17) + "-" + previewHost), ""},
		{"prefixes: 64-char first label", previewPfx, host(strings.Repeat("a", 64-17) + "-" + previewHost), RuleIngressHost},
		{"prefixes: empty prefix", previewPfx, host("-" + previewHost), RuleIngressHost},
		{"prefixes: uppercase prefix", previewPfx, host("GS-" + previewHost), RuleIngressHost},
		{"prefixes: dot in prefix", previewPfx, host("a.b-" + previewHost), RuleIngressHost},
		{"prefixes: dot instead of hyphen is a subdomain", previewPfx, host("gs." + previewHost), RuleIngressHost},
		{"prefixes: wildcard", previewPfx, host("*-" + previewHost), RuleIngressHost},
		{"prefixes: another env's label", previewPfx, host("gs-fedcba9876543210.preview.example.com"), RuleIngressHost},
		{"prefixes: label suffix trick", previewPfx, host("gs-x" + previewHost), RuleIngressHost},
		{"prefixes: host as prefix of evil", previewPfx, host("gs-" + previewHost + ".evil.com"), RuleIngressHost},
		{"prefixes: label under another domain", previewPfx, host("gs-0123456789abcdef.evil.example.com"), RuleIngressHost},
		{"prefixes: tls dot in prefix", previewPfx, tlsHost("a.b-" + previewHost), RuleIngressTLSHost},
		{"prefixes: tls empty prefix", previewPfx, tlsHost("-" + previewHost), RuleIngressTLSHost},
		{"prefixes: tls another env's label", previewPfx, tlsHost("gs-fedcba9876543210.preview.example.com"), RuleIngressTLSHost},
		{"prefixes: tls foreign domain", previewPfx, tlsHost("gs-0123456789abcdef.evil.example.com"), RuleIngressTLSHost},
		{"prefixes off: prefix refused", previewOn, host("gs-" + previewHost), RuleIngressHost},
		{"prefixes off: subdomains on does not admit a prefix", previewSub, host("gs-" + previewHost), RuleIngressHost},
		{"prefixes on: subdomains stay refused", previewPfx, host("gs." + previewHost), RuleIngressHost},
		{"both: prefix", previewBoth, host("gs-" + previewHost), ""},
		{"both: subdomain", previewBoth, host("gs." + previewHost), ""},
		{"both: prefix on a subdomain", previewBoth, host("a.gs-" + previewHost), RuleIngressHost},
		{"implementation specific", previewOn, func(m map[string]any) { path0(m)["pathType"] = "ImplementationSpecific" }, RuleIngressPath},
		{"no pathType", previewOn, func(m map[string]any) { delete(path0(m), "pathType") }, RuleIngressPath},
		{"regex path", previewOn, path("/(.*)"), RuleIngressPath},
		{"config injection path", previewOn, path("/a;}location / {"), RuleIngressPath},
		{"relative path", previewOn, path("api"), RuleIngressPath},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := validate(ingress(tc.mut), Input{Namespace: ns, Preview: tc.in})
			if tc.want == "" {
				if len(v) != 0 {
					t.Fatalf("violations %v, want none", v)
				}
				return
			}
			for _, x := range v {
				if x.Rule == tc.want {
					return
				}
			}
			t.Fatalf("violations %v, want one with rule %s", v, tc.want)
		})
	}
}

// PinnedCases is the table shared with the admission policy test
// (internal/controller): Go and CEL must agree on every row.
type PinnedCases struct {
	Key   string              `json:"key"`
	Pins  map[string][]string `json:"pins"`
	Cases []struct {
		Name    string `json:"name"`
		Value   string `json:"value"`
		Allowed bool   `json:"allowed"`
	} `json:"cases"`
}

func TestValidatePinnedAnnotation(t *testing.T) {
	raw, err := os.ReadFile("testdata/pinned_values.json")
	if err != nil {
		t.Fatal(err)
	}
	var tbl PinnedCases
	if err := json.Unmarshal(raw, &tbl); err != nil {
		t.Fatal(err)
	}
	in := PreviewInput{Host: previewHost, Class: "nginx", Pinned: tbl.Pins}
	for _, c := range tbl.Cases {
		t.Run(c.Name, func(t *testing.T) {
			v := validate(ingress(annotateTo(tbl.Key, c.Value)), Input{Namespace: ns, Preview: in})
			if c.Allowed != (len(v) == 0) {
				t.Fatalf("value %q: violations %v, want allowed=%t", c.Value, v, c.Allowed)
			}
		})
	}
	// A denial names the key and, when it has pins, its allowed values only.
	pinned := validate(ingress(annotateTo(tbl.Key, "ns-evil@kubernetescrd")), Input{Namespace: ns, Preview: in})
	if len(pinned) != 1 || !strings.Contains(pinned[0].Detail, `annotation "`+tbl.Key+`" must equal one of its pinned values`) || !strings.Contains(pinned[0].Detail, `(got "ns-evil@kubernetescrd")`) || strings.Contains(pinned[0].Detail, "allowed:") {
		t.Errorf("pinned key, wrong value: %v", pinned)
	}
	bare := validate(ingress(annotateTo("example.com/other", "x")), Input{Namespace: ns, Preview: in})
	if len(bare) != 1 || bare[0].Detail != `annotation "example.com/other" is not allowed on a preview Ingress (allowed: [])` {
		t.Errorf("unpinned key keeps the original message: %v", bare)
	}
	// The key alone, or its value on another key, never passes.
	if v := validate(ingress(annotateTo("example.com/other", tbl.Cases[0].Value)), Input{Namespace: ns, Preview: in}); len(v) == 0 {
		t.Error("a pinned value on another key was allowed")
	}
}

// Charts read their preview host and class from .Values.stackyard.host and
// .ingressClass; both are empty when previews are off.
func TestRenderInjectsPreviewHost(t *testing.T) {
	files := map[string][]byte{
		"Chart.yaml":          []byte("apiVersion: v2\nname: h\nversion: 0.1.0\n"),
		"templates/host.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: host\ndata:\n  host: {{ .Values.stackyard.host | quote }}\n  class: {{ .Values.stackyard.ingressClass | quote }}\n"),
	}
	for _, in := range []PreviewInput{previewOn, {}} {
		i := input
		i.Preview = in
		objs, err := Render(t.Context(), files, i)
		if err != nil {
			t.Fatal(err)
		}
		if got, _, _ := unstructured.NestedString(objs[0].Object, "data", "host"); got != in.Host {
			t.Errorf("host = %q, want %q", got, in.Host)
		}
		if got, _, _ := unstructured.NestedString(objs[0].Object, "data", "class"); got != in.Class {
			t.Errorf("class = %q, want %q", got, in.Class)
		}
	}
}
