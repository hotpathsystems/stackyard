package main

import (
	"flag"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/hotpathsystems/stackyard/internal/apply"
)

func TestParsePreview(t *testing.T) {
	ok := func(domain, annotations string) []string {
		return []string{domain, "nginx", annotations, "ingress-nginx", "app.kubernetes.io/name=ingress-nginx,app.kubernetes.io/component=controller"}
	}
	for _, tc := range []struct {
		name    string
		args    []string // domain, class, annotations, controller namespace, pod labels
		wantErr bool
	}{
		{"off", []string{"", "", "", "", ""}, false},
		{"on", ok("preview.example.com", ""), false},
		{"allowlisted annotation", ok("preview.example.com", "cert-manager.io/cluster-issuer"), false},
		{"no class", []string{"preview.example.com", "", "", "ingress-nginx", "a=b"}, true},
		{"no controller namespace", []string{"preview.example.com", "nginx", "", "", "a=b"}, true},
		{"no pod labels", []string{"preview.example.com", "nginx", "", "ingress-nginx", ""}, true},
		{"bad pod label", []string{"preview.example.com", "nginx", "", "ingress-nginx", "novalue"}, true},
		{"uppercase domain", ok("Preview.example.com", ""), true},
		{"trailing dot", ok("preview.example.com.", ""), true},
		{"leading dot", ok(".preview.example.com", ""), true},
		{"single label", ok("localhost", ""), true},
		{"empty annotation entry", ok("preview.example.com", "cert-manager.io/cluster-issuer,,"), true},
		{"snippet annotation", ok("preview.example.com", "nginx.ingress.kubernetes.io/configuration-snippet"), true},
		{"server-alias", ok("preview.example.com", "nginx.ingress.kubernetes.io/server-alias"), true},
		{"auth-url", ok("preview.example.com", "nginx.ingress.kubernetes.io/auth-url"), true},
		{"use-regex", ok("preview.example.com", "nginx.ingress.kubernetes.io/use-regex"), true},
		{"class annotation", ok("preview.example.com", "kubernetes.io/ingress.class"), true},
		{"traefik router", ok("preview.example.com", "traefik.ingress.kubernetes.io/router.middlewares"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := parsePreview(previewArgs{Domain: tc.args[0], Class: tc.args[1], Annotations: tc.args[2], ControllerNS: tc.args[3], PodLabels: tc.args[4]})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %t", err, tc.wantErr)
			}
			if err != nil || tc.args[0] == "" {
				if p != nil {
					t.Fatalf("got config %+v, want none", p)
				}
				return
			}
			want := map[string]string{"app.kubernetes.io/name": "ingress-nginx", "app.kubernetes.io/component": "controller"}
			if p.Domain != tc.args[0] || p.Class != "nginx" || p.ControllerNamespace != "ingress-nginx" || !maps.Equal(p.ControllerPodLabels, want) || p.Subdomains {
				t.Fatalf("got %+v", p)
			}
		})
	}
}

// okArgs is a valid preview setting; mut edits a copy.
func okArgs(mut func(*previewArgs)) previewArgs {
	a := previewArgs{Domain: "preview.example.com", Class: "nginx", ControllerNS: "ingress-nginx", PodLabels: "a=b"}
	mut(&a)
	return a
}

func TestParsePreviewSubdomains(t *testing.T) {
	p, err := parsePreview(okArgs(func(a *previewArgs) { a.Subdomains = true }))
	if err != nil || !p.Subdomains {
		t.Fatalf("on: %+v, %v; want Subdomains", p, err)
	}
	if _, err := parsePreview(previewArgs{Subdomains: true}); err == nil {
		t.Error("subdomains without a preview domain: want an error")
	}
}

func TestParsePreviewPrefixes(t *testing.T) {
	p, err := parsePreview(okArgs(func(a *previewArgs) { a.Prefixes = true }))
	if err != nil || !p.Prefixes || p.Subdomains {
		t.Fatalf("on: %+v, %v; want Prefixes only", p, err)
	}
	if p, err := parsePreview(okArgs(func(a *previewArgs) { a.Subdomains, a.Prefixes = true, true })); err != nil || !p.Subdomains || !p.Prefixes {
		t.Fatalf("both: %+v, %v; want both set", p, err)
	}
	if _, err := parsePreview(previewArgs{Prefixes: true}); err == nil {
		t.Error("prefixes without a preview domain: want an error")
	}
}

func TestParsePreviewPinned(t *testing.T) {
	const mw = "traefik.ingress.kubernetes.io/router.middlewares"
	parse := func(pins string) (*apply.Preview, error) {
		return parsePreview(okArgs(func(a *previewArgs) { a.Pinned = pins }))
	}
	// Commas stay in the value; a pinned key may be one a bare key may not be.
	p, err := parse(mw + "=ns-b@kubernetescrd,ns-c@kubernetescrd\n" + mw + "=ns-a@kubernetescrd\n" + mw + "=ns-a@kubernetescrd")
	want := map[string][]string{mw: {"ns-a@kubernetescrd", "ns-b@kubernetescrd,ns-c@kubernetescrd"}}
	if err != nil || !maps.EqualFunc(p.Pinned, want, slices.Equal) {
		t.Fatalf("got %+v, %v; want sorted, de-duplicated %q", p, err, want)
	}
	if p, err := parse(""); err != nil || p.Pinned != nil {
		t.Errorf("no pins: %+v, %v", p, err)
	}
	// A block scalar ends in one newline; that is not an empty line.
	if p, err := parse(mw + "=a\n" + mw + "=b\n"); err != nil || len(p.Pinned[mw]) != 2 {
		t.Errorf("one trailing newline: %+v, %v; want it tolerated", p, err)
	}
	// A bare dangerous key is still refused.
	if _, err := parsePreview(okArgs(func(a *previewArgs) { a.Annotations = mw })); err == nil {
		t.Error("bare dangerous key: want an error")
	}
	// A key listed bare and pinned is ambiguous: refused.
	if _, err := parsePreview(okArgs(func(a *previewArgs) {
		a.Annotations = "cert-manager.io/cluster-issuer"
		a.Pinned = "cert-manager.io/cluster-issuer=x"
	})); err == nil || !strings.Contains(err.Error(), "cert-manager.io/cluster-issuer") {
		t.Errorf("key both bare and pinned: err = %v, want one naming the key", err)
	}
	for name, pins := range map[string]string{
		"no equals":       mw,
		"empty value":     mw + "=",
		"padded value":    mw + "= a",
		"trailing space":  mw + "=a ",
		"bad key":         "not a key=a",
		"empty key":       "=a",
		"empty line":      mw + "=a\n\n" + mw + "=b",
		"two trailing nl": mw + "=a\n\n",
	} {
		if _, err := parse(pins); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if _, err := parsePreview(previewArgs{Pinned: mw + "=a"}); err == nil {
		t.Error("pins without a preview domain: want an error")
	}
}

func TestPreviewFlagsPinned(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	get := previewFlags(fs)
	if err := fs.Parse([]string{"--preview-domain=preview.test", "--preview-ingress-class=nginx", "--preview-controller-namespace=ingress-nginx", "--preview-controller-pod-labels=a=b", "--preview-ingress-annotation-values=a.example/b=x,y\na.example/b=z"}); err != nil {
		t.Fatal(err)
	}
	p, err := get()
	if err != nil || !maps.EqualFunc(p.Pinned, map[string][]string{"a.example/b": {"x,y", "z"}}, slices.Equal) {
		t.Fatalf("got %+v, %v", p, err)
	}
}

func TestPreviewFlags(t *testing.T) {
	base := []string{"--preview-domain=preview.test", "--preview-ingress-class=nginx", "--preview-controller-namespace=ingress-nginx", "--preview-controller-pod-labels=a=b"}
	for _, tc := range []struct {
		name               string
		extra              []string
		subdomains, prefix bool
	}{
		{"neither", nil, false, false},
		{"prefixes", []string{"--preview-prefixes"}, false, true},
		{"subdomains", []string{"--preview-subdomains"}, true, false},
		{"both", []string{"--preview-subdomains", "--preview-prefixes"}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet("t", flag.ContinueOnError)
			get := previewFlags(fs)
			if err := fs.Parse(append(slices.Clone(base), tc.extra...)); err != nil {
				t.Fatal(err)
			}
			p, err := get()
			if err != nil || p.Subdomains != tc.subdomains || p.Prefixes != tc.prefix {
				t.Fatalf("got %+v, %v; want Subdomains %t Prefixes %t", p, err, tc.subdomains, tc.prefix)
			}
		})
	}
}

func TestCheckGitHubURL(t *testing.T) {
	for _, tc := range []struct {
		url      string
		insecure bool
		wantErr  bool
	}{
		{"https://api.github.com", false, false},
		{"http://fakegithub.stackyard-system.svc", false, true},
		{"http://fakegithub.stackyard-system.svc", true, false},
		{"ftp://example.com", true, true},
		{"api.github.com", true, true},
		{"", false, true},
	} {
		if err := checkGitHubURL(tc.url, tc.insecure); (err != nil) != tc.wantErr {
			t.Errorf("checkGitHubURL(%q, %t) = %v, wantErr %t", tc.url, tc.insecure, err, tc.wantErr)
		}
	}
}
