package render

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

const (
	presetNS     = "sy-x"
	presetHost   = "abcd1234abcd1234.preview.example.test"
	presetDomain = "preview.example.test"
	pinDigest    = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

// loadPreset returns the compiled custom kind and the ready check of the
// preset file's only CustomKind.
func loadPreset(t *testing.T, file string) (key string, k CustomKind, rc *ReadyCheck) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "examples", "chartpolicy", file))
	if err != nil {
		t.Fatal(err)
	}
	docs := strings.Split(string(raw), "\n---\n")
	if len(docs) != 2 {
		t.Fatalf("%s: %d YAML documents, want the ceiling and the policy", file, len(docs))
	}
	var p v1.ChartPolicy
	if err := yaml.UnmarshalStrict([]byte(docs[1]), &p); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	if p.Kind != "ChartPolicy" || len(p.Spec.CustomKinds) != 1 {
		t.Fatalf("%s: want a ChartPolicy with one custom kind, got %s with %d", file, p.Kind, len(p.Spec.CustomKinds))
	}
	ck := p.Spec.CustomKinds[0]
	if k, err = CompileCustomKind(ck); err != nil {
		t.Fatalf("%s: CompileCustomKind: %v", file, err)
	}
	if rc, err = CompileReady(ck.Ready); err != nil {
		t.Fatalf("%s: CompileReady: %v", file, err)
	}
	return ck.Kind, k, rc
}

// presetObject parses base and applies mut to it; the namespace is the environment's.
func presetObject(t *testing.T, base string, mut func(m map[string]any)) *unstructured.Unstructured {
	t.Helper()
	m := map[string]any{}
	if err := yaml.Unmarshal([]byte(base), &m); err != nil {
		t.Fatal(err)
	}
	m["metadata"].(map[string]any)["namespace"] = presetNS
	if mut != nil {
		mut(m)
	}
	return &unstructured.Unstructured{Object: m}
}

// presetCase is one object and the exact rule messages it must fail (none: accepted).
type presetCase struct {
	name string
	mut  func(m map[string]any)
	want []string
}

func runPresetCases(t *testing.T, file, base string, cases []presetCase) {
	t.Helper()
	key, k, _ := loadPreset(t, file)
	in := Input{
		Namespace: presetNS, Environment: "alice", System: "team-a/shop",
		Preview: PreviewInput{Host: presetHost, Domain: presetDomain},
		Custom:  map[string]CustomKind{key: k},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, v := range validate(presetObject(t, base, tc.mut), in) {
				if v.Rule != RuleCustomKind {
					t.Errorf("unexpected rule %s: %s", v.Rule, v.Detail)
				}
				got = append(got, v.Detail)
			}
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("violations:\n got  %q\n want %q", got, tc.want)
			}
		})
	}
}

// sub returns the map at m[path...], creating nothing.
func sub(m map[string]any, path ...string) map[string]any {
	for _, p := range path {
		m = m[p].(map[string]any)
	}
	return m
}

const presetExternalSecret = `
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata: {name: db}
spec:
  secretStoreRef: {kind: ClusterSecretStore, name: pr-envs}
  target: {name: db, creationPolicy: Owner, deletionPolicy: Retain}
  data:
    - secretKey: password
      remoteRef: {key: pr-envs/team-a/shop/db, property: password}
  dataFrom:
    - extract: {key: pr-envs/team-a/shop/app}
      rewrite: [{regexp: {source: "^", target: "x_"}}]
`

func TestPresetExternalSecret(t *testing.T) {
	const (
		store = "secretStoreRef must be the ClusterSecretStore pr-envs"
		keys  = "spec.data remoteRef.key must start with pr-envs/<system>/ and not contain .."
		srcRf = "sourceRef is not allowed in spec.data or spec.dataFrom"
		from  = "spec.dataFrom entries must be extract only, with a key under pr-envs/<system>/"
		cp    = "target.creationPolicy must be Owner (or unset)"
		mf    = "target.manifest is not allowed"
		tf    = "target.template.templateFrom is not allowed"
		tn    = "target.name must be unset or equal metadata.name"
	)
	spec := func(m map[string]any) map[string]any { return sub(m, "spec") }
	data0 := func(m map[string]any) map[string]any { return spec(m)["data"].([]any)[0].(map[string]any) }
	from0 := func(m map[string]any) map[string]any { return spec(m)["dataFrom"].([]any)[0].(map[string]any) }
	runPresetCases(t, "external-secret.yaml", presetExternalSecret, []presetCase{
		{"valid", nil, nil},
		{"no target, data, dataFrom", func(m map[string]any) {
			delete(spec(m), "target")
			delete(spec(m), "data")
			delete(spec(m), "dataFrom")
		}, nil},
		{"creationPolicy unset, deletionPolicy Delete", func(m map[string]any) {
			delete(sub(m, "spec", "target"), "creationPolicy")
			sub(m, "spec", "target")["deletionPolicy"] = "Delete"
		}, nil},
		{"SecretStore kind", func(m map[string]any) { sub(m, "spec", "secretStoreRef")["kind"] = "SecretStore" }, []string{store}},
		{"other store", func(m map[string]any) { sub(m, "spec", "secretStoreRef")["name"] = "evil" }, []string{store}},
		{"no store kind", func(m map[string]any) { delete(sub(m, "spec", "secretStoreRef"), "kind") }, []string{store}},
		{"no store", func(m map[string]any) { delete(spec(m), "secretStoreRef") }, []string{store}},
		{"other system's key", func(m map[string]any) {
			data0(m)["remoteRef"].(map[string]any)["key"] = "pr-envs/team-a/other/db"
		}, []string{keys}},
		{"key prefix without slash", func(m map[string]any) {
			data0(m)["remoteRef"].(map[string]any)["key"] = "pr-envs/team-a/shop2/db"
		}, []string{keys}},
		{"key climbs out", func(m map[string]any) {
			data0(m)["remoteRef"].(map[string]any)["key"] = "pr-envs/team-a/shop/../other/db"
		}, []string{keys}},
		{"data without remoteRef", func(m map[string]any) { delete(data0(m), "remoteRef") }, []string{keys}},
		{"data sourceRef", func(m map[string]any) {
			data0(m)["sourceRef"] = map[string]any{"storeRef": map[string]any{"name": "evil", "kind": "ClusterSecretStore"}}
		}, []string{srcRf}},
		{"data sourceRef generatorRef", func(m map[string]any) {
			data0(m)["sourceRef"] = map[string]any{"generatorRef": map[string]any{"kind": "Password", "name": "x"}}
		}, []string{srcRf}},
		{"dataFrom find", func(m map[string]any) {
			spec(m)["dataFrom"] = []any{map[string]any{"find": map[string]any{"name": map[string]any{"regexp": ".*"}}}}
		}, []string{from}},
		{"dataFrom extract plus find", func(m map[string]any) {
			from0(m)["find"] = map[string]any{"tags": map[string]any{"a": "b"}}
		}, []string{from}},
		{"dataFrom sourceRef", func(m map[string]any) {
			from0(m)["sourceRef"] = map[string]any{"storeRef": map[string]any{"name": "evil"}}
		}, []string{srcRf}},
		{"dataFrom other key", func(m map[string]any) { from0(m)["extract"].(map[string]any)["key"] = "prod/db" }, []string{from}},
		{"dataFrom key climbs out", func(m map[string]any) {
			from0(m)["extract"].(map[string]any)["key"] = "pr-envs/team-a/shop/../other/x"
		}, []string{from}},
		{"dataFrom key of a lookalike System", func(m map[string]any) {
			from0(m)["extract"].(map[string]any)["key"] = "pr-envs/team-a/shop2/x"
		}, []string{from}},
		{"dataFrom without extract", func(m map[string]any) { delete(from0(m), "extract") }, []string{from}},
		{"creationPolicy Merge", func(m map[string]any) { sub(m, "spec", "target")["creationPolicy"] = "Merge" }, []string{cp}},
		{"creationPolicy Orphan", func(m map[string]any) { sub(m, "spec", "target")["creationPolicy"] = "Orphan" }, []string{cp}},
		{"creationPolicy None", func(m map[string]any) { sub(m, "spec", "target")["creationPolicy"] = "None" }, []string{cp}},
		{"target manifest", func(m map[string]any) {
			sub(m, "spec", "target")["manifest"] = map[string]any{"apiVersion": "v1", "kind": "ConfigMap"}
		}, []string{mf}},
		{"target templateFrom", func(m map[string]any) {
			sub(m, "spec", "target")["template"] = map[string]any{"templateFrom": []any{
				map[string]any{"secret": map[string]any{"name": "other", "items": []any{map[string]any{"key": "k", "templateAs": "Values"}}}}}}
		}, []string{tf}},
		{"target template without templateFrom", func(m map[string]any) {
			sub(m, "spec", "target")["template"] = map[string]any{"type": "Opaque"}
		}, nil},
		{"target name of another Secret", func(m map[string]any) { sub(m, "spec", "target")["name"] = "postgres-binding" }, []string{tn}},
		{"target name unset", func(m map[string]any) { delete(sub(m, "spec", "target"), "name") }, nil},
	})
}

func TestPresetExternalSecretReady(t *testing.T) {
	_, _, rc := loadPreset(t, "external-secret.yaml")
	cond := func(s string) map[string]any {
		return map[string]any{"status": map[string]any{"conditions": []any{
			map[string]any{"type": "Ready", "status": s}}}}
	}
	for name, tc := range map[string]struct {
		obj  map[string]any
		want bool
	}{
		"ready":         {cond("True"), true},
		"not ready":     {cond("False"), false},
		"no status yet": {map[string]any{"spec": map[string]any{}}, false},
		"no conditions": {map[string]any{"status": map[string]any{}}, false},
		"other condition": {map[string]any{"status": map[string]any{"conditions": []any{
			map[string]any{"type": "Other", "status": "True"}}}}, false},
	} {
		t.Run(name, func(t *testing.T) { assertReady(t, rc, tc.obj, tc.want) })
	}
}

func assertReady(t *testing.T, rc *ReadyCheck, obj map[string]any, want bool) {
	t.Helper()
	got, err := rc.Ready(obj)
	if err != nil || got != want {
		t.Errorf("Ready = %v, %v; want %v", got, err, want)
	}
}

const presetIngressRoute = `
apiVersion: traefik.io/v1alpha1
kind: IngressRoute
metadata: {name: web}
spec:
  entryPoints: [websecure]
  routes:
    - kind: Rule
      match: "Host(` + "`abcd1234abcd1234.preview.example.test`" + `)"
      services: [{name: web, port: 80}]
      middlewares: [{name: strip}]
`

func TestPresetTraefikIngressRoute(t *testing.T) {
	const (
		match = "every route must match exactly Host(`<previewHost>`), optionally && PathPrefix(`/<path>`)"
		refs  = "services and middlewares must be in this namespace: no namespace field, no TraefikService, no @provider names, no serversTransport from another provider"
		eps   = "entryPoints must be set, and only websecure"
		tls   = "tls must be empty: the cluster default certificate serves the preview host"
	)
	host := "Host(`" + presetHost + "`)"
	route0 := func(m map[string]any) map[string]any { return sub(m, "spec")["routes"].([]any)[0].(map[string]any) }
	setMatch := func(s string) func(m map[string]any) {
		return func(m map[string]any) { route0(m)["match"] = s }
	}
	spec := func(m map[string]any) map[string]any { return sub(m, "spec") }
	cases := []presetCase{
		{"valid", nil, nil},
		{"path prefix", setMatch(host + " && PathPrefix(`/api/v1.2/a_b~c%20-d`)"), nil},
		{"root path prefix", setMatch(host + " && PathPrefix(`/`)"), nil},
		{"tls empty", func(m map[string]any) { spec(m)["tls"] = map[string]any{} }, nil},
		{"service kind Service", func(m map[string]any) {
			route0(m)["services"] = []any{map[string]any{"name": "web", "kind": "Service"}}
		}, nil},
		{"no middlewares", func(m map[string]any) { delete(route0(m), "middlewares") }, nil},
		{"serversTransport in namespace", func(m map[string]any) {
			route0(m)["services"] = []any{map[string]any{"name": "web", "serversTransport": "local"}}
		}, nil},
		{"serversTransport from another provider", func(m map[string]any) {
			route0(m)["services"] = []any{map[string]any{"name": "web", "serversTransport": "mtls@file"}}
		}, []string{refs}},

		{"or another host", setMatch(host + " || Host(`evil.example.test`)"), []string{match}},
		{"or in front", setMatch("Host(`evil.example.test`) || " + host), []string{match}},
		{"HostRegexp", setMatch("HostRegexp(`.+`)"), []string{match}},
		{"HostRegexp clause", setMatch(host + " && HostRegexp(`.+`)"), []string{match}},
		{"HostSNI", setMatch("HostSNI(`*`)"), []string{match}},
		{"two hosts in one Host", setMatch("Host(`" + presetHost + "`,`evil.example.test`)"), []string{match}},
		{"different host", setMatch("Host(`evil.example.test`)"), []string{match}},
		{"dot as wildcard", setMatch("Host(`abcd1234abcd1234Xpreview.example.test`)"), []string{match}},
		{"subdomain of host", setMatch("Host(`x." + presetHost + "`)"), []string{match}},
		{"leading space", setMatch(" " + host), []string{match}},
		{"trailing space", setMatch(host + " "), []string{match}},
		{"trailing newline", setMatch(host + "\n"), []string{match}},
		{"extra spaces around &&", setMatch(host + "  &&  PathPrefix(`/a`)"), []string{match}},
		{"newline before &&", setMatch(host + "\n&& PathPrefix(`/a`)"), []string{match}},
		{"ClientIP clause", setMatch(host + " && ClientIP(`0.0.0.0/0`)"), []string{match}},
		{"Header clause", setMatch(host + " && Header(`X-A`, `b`)"), []string{match}},
		{"path then more", setMatch(host + " && PathPrefix(`/a`) || Host(`x`)"), []string{match}},
		{"path with backtick", setMatch(host + " && PathPrefix(`/a`) && Host(`x`)"), []string{match}},
		{"path with space", setMatch(host + " && PathPrefix(`/a b`)"), []string{match}},
		{"path with quote", setMatch(host + " && PathPrefix(`/a'`)"), []string{match}},
		{"path newline", setMatch(host + " && PathPrefix(`/a\nb`)"), []string{match}},
		{"path without leading slash", setMatch(host + " && PathPrefix(`a`)"), []string{match}},
		{"empty match", setMatch(""), []string{match}},
		{"no match", func(m map[string]any) { delete(route0(m), "match") }, []string{match}},
		{"no kind", func(m map[string]any) { delete(route0(m), "kind") }, []string{match}},
		{"other kind", func(m map[string]any) { route0(m)["kind"] = "Other" }, []string{match}},
		{"path without closing", setMatch(host + " && PathPrefix(`/abc"), []string{match}},
		{"second route bad", func(m map[string]any) {
			spec(m)["routes"] = append(spec(m)["routes"].([]any), map[string]any{"kind": "Rule", "match": "Host(`x`)"})
		}, []string{match}},

		{"service namespace", func(m map[string]any) {
			route0(m)["services"] = []any{map[string]any{"name": "web", "namespace": "kube-system"}}
		}, []string{refs}},
		{"TraefikService", func(m map[string]any) {
			route0(m)["services"] = []any{map[string]any{"name": "web", "kind": "TraefikService"}}
		}, []string{refs}},
		{"other service kind", func(m map[string]any) {
			route0(m)["services"] = []any{map[string]any{"name": "web", "kind": "Other"}}
		}, []string{refs}},
		{"second route foreign service", func(m map[string]any) {
			spec(m)["routes"] = append(spec(m)["routes"].([]any), map[string]any{"kind": "Rule", "match": host,
				"services": []any{map[string]any{"name": "x", "namespace": "kube-system"}}})
		}, []string{refs}},
		{"service provider name", func(m map[string]any) {
			route0(m)["services"] = []any{map[string]any{"name": "web@file"}}
		}, []string{refs}},
		{"middleware namespace", func(m map[string]any) {
			route0(m)["middlewares"] = []any{map[string]any{"name": "auth", "namespace": "other"}}
		}, []string{refs}},
		{"middleware provider name", func(m map[string]any) {
			route0(m)["middlewares"] = []any{map[string]any{"name": "auth@file"}}
		}, []string{refs}},

		{"no entryPoints", func(m map[string]any) { delete(spec(m), "entryPoints") }, []string{eps}},
		{"empty entryPoints", func(m map[string]any) { spec(m)["entryPoints"] = []any{} }, []string{eps}},
		{"web entrypoint", func(m map[string]any) { spec(m)["entryPoints"] = []any{"web"} }, []string{eps}},
		{"websecure plus traefik", func(m map[string]any) { spec(m)["entryPoints"] = []any{"websecure", "traefik"} }, []string{eps}},

		{"tls secretName", func(m map[string]any) { spec(m)["tls"] = map[string]any{"secretName": "wildcard"} }, []string{tls}},
		{"tls options", func(m map[string]any) {
			spec(m)["tls"] = map[string]any{"options": map[string]any{"name": "o", "namespace": "kube-system"}}
		}, []string{tls}},
		{"tls store", func(m map[string]any) {
			spec(m)["tls"] = map[string]any{"store": map[string]any{"name": "s", "namespace": "kube-system"}}
		}, []string{tls}},
		{"tls certResolver", func(m map[string]any) { spec(m)["tls"] = map[string]any{"certResolver": "le"} }, []string{tls}},
	}
	runPresetCases(t, "traefik-ingressroute.yaml", presetIngressRoute, cases)

	t.Run("preview off", func(t *testing.T) {
		key, k, _ := loadPreset(t, "traefik-ingressroute.yaml")
		in := Input{Namespace: presetNS, System: "team-a/shop", Custom: map[string]CustomKind{key: k}}
		var got []string
		for _, v := range validate(presetObject(t, presetIngressRoute, nil), in) {
			got = append(got, v.Detail)
		}
		// The match rule fails too: Host(``) is not what the route says.
		if len(got) != 2 || got[0] != "preview Ingress is off, so there is no host to route" || got[1] != match {
			t.Errorf("violations = %q", got)
		}
	})

	t.Run("ready is unset", func(t *testing.T) {
		if _, _, rc := loadPreset(t, "traefik-ingressroute.yaml"); rc != nil {
			t.Error("IngressRoute has no status; ready must stay unset")
		}
	})
}

const presetFleet = `
apiVersion: agones.dev/v1
kind: Fleet
metadata: {name: arena}
spec:
  replicas: 2
  template:
    spec:
      ports:
        - {name: game, containerPort: 7654, portPolicy: None}
      template:
        spec:
          containers:
            - name: game
              image: registry.example.test/game` + pinDigest + `
          initContainers:
            - name: init
              image: registry.example.test/init:1` + pinDigest + `
`

func TestPresetAgonesFleet(t *testing.T) {
	const (
		ports = "every game server port must set portPolicy: None"
		repl  = "spec.replicas must be set and at most 10"
		host  = "hostNetwork, hostPID and hostIPC are not allowed"
		img   = "every container and initContainer image must be pinned by @sha256:<64 hex>"
		hp    = "hostPath volumes are not allowed"
		sc    = "privileged, allowPrivilegeEscalation true and added capabilities are not allowed"
	)
	spec := func(m map[string]any) map[string]any { return sub(m, "spec") }
	pod := func(m map[string]any) map[string]any { return sub(m, "spec", "template", "spec", "template", "spec") }
	ctr := func(m map[string]any) map[string]any { return pod(m)["containers"].([]any)[0].(map[string]any) }
	initCtr := func(m map[string]any) map[string]any { return pod(m)["initContainers"].([]any)[0].(map[string]any) }
	port0 := func(m map[string]any) map[string]any {
		return sub(m, "spec", "template", "spec")["ports"].([]any)[0].(map[string]any)
	}
	sec := func(k string, v any) func(m map[string]any) {
		return func(m map[string]any) { ctr(m)["securityContext"] = map[string]any{k: v} }
	}
	runPresetCases(t, "agones-fleet.yaml", presetFleet, []presetCase{
		{"valid", nil, nil},
		{"ten replicas", func(m map[string]any) { spec(m)["replicas"] = int64(10) }, nil},
		{"container port without hostPort", func(m map[string]any) {
			ctr(m)["ports"] = []any{map[string]any{"containerPort": int64(7777)}}
		}, nil},
		{"container hostPort", func(m map[string]any) {
			ctr(m)["ports"] = []any{map[string]any{"containerPort": int64(7777), "hostPort": int64(7777)}}
		}, []string{"container hostPort is not allowed"}},
		{"initContainer hostPort", func(m map[string]any) {
			initCtr(m)["ports"] = []any{map[string]any{"containerPort": int64(7777), "hostPort": int64(7777)}}
		}, []string{"container hostPort is not allowed"}},
		{"hostPort zero", func(m map[string]any) {
			ctr(m)["ports"] = []any{map[string]any{"containerPort": int64(7777), "hostPort": int64(0)}}
		}, nil},
		{"no ports, no initContainers", func(m map[string]any) {
			delete(sub(m, "spec", "template", "spec"), "ports")
			delete(pod(m), "initContainers")
		}, nil},
		{"safe securityContext", func(m map[string]any) {
			ctr(m)["securityContext"] = map[string]any{
				"privileged": false, "allowPrivilegeEscalation": false,
				"capabilities": map[string]any{"drop": []any{"ALL"}, "add": []any{}},
			}
		}, nil},
		{"hostNetwork false", func(m map[string]any) { pod(m)["hostNetwork"] = false }, nil},

		{"Dynamic port", func(m map[string]any) { port0(m)["portPolicy"] = "Dynamic" }, []string{ports}},
		{"Static port", func(m map[string]any) { port0(m)["portPolicy"] = "Static" }, []string{ports}},
		{"Passthrough port", func(m map[string]any) { port0(m)["portPolicy"] = "Passthrough" }, []string{ports}},
		{"default (unset) port policy", func(m map[string]any) { delete(port0(m), "portPolicy") }, []string{ports}},

		{"eleven replicas", func(m map[string]any) { spec(m)["replicas"] = int64(11) }, []string{repl}},
		{"eleven replicas as float", func(m map[string]any) { spec(m)["replicas"] = float64(11) }, []string{repl}},
		{"no replicas", func(m map[string]any) { delete(spec(m), "replicas") }, []string{repl}},

		{"hostNetwork", func(m map[string]any) { pod(m)["hostNetwork"] = true }, []string{host}},
		{"hostPID", func(m map[string]any) { pod(m)["hostPID"] = true }, []string{host}},
		{"hostIPC", func(m map[string]any) { pod(m)["hostIPC"] = true }, []string{host}},

		{"tag only", func(m map[string]any) { ctr(m)["image"] = "registry.example.test/game:1" }, []string{img}},
		{"short pinDigest", func(m map[string]any) { ctr(m)["image"] = "registry.example.test/game@sha256:abc" }, []string{img}},
		{"uppercase pinDigest", func(m map[string]any) {
			ctr(m)["image"] = "registry.example.test/game@sha256:" + strings.Repeat("A", 64)
		}, []string{img}},
		{"pinDigest then junk", func(m map[string]any) { ctr(m)["image"] = "registry.example.test/game" + pinDigest + "x" }, []string{img}},
		{"no image", func(m map[string]any) { delete(ctr(m), "image") }, []string{img}},
		{"initContainer unpinned", func(m map[string]any) { initCtr(m)["image"] = "busybox:latest" }, []string{img}},

		{"hostPath volume", func(m map[string]any) {
			pod(m)["volumes"] = []any{map[string]any{"name": "h", "hostPath": map[string]any{"path": "/"}}}
		}, []string{hp}},

		{"privileged", sec("privileged", true), []string{sc}},
		{"allowPrivilegeEscalation", sec("allowPrivilegeEscalation", true), []string{sc}},
		{"added capability", sec("capabilities", map[string]any{"add": []any{"NET_ADMIN"}}), []string{sc}},
		{"initContainer privileged", func(m map[string]any) {
			initCtr(m)["securityContext"] = map[string]any{"privileged": true}
		}, []string{sc}},
	})
}

func TestPresetAgonesFleetReady(t *testing.T) {
	_, _, rc := loadPreset(t, "agones-fleet.yaml")
	obj := func(replicas any, status map[string]any) map[string]any {
		m := map[string]any{"spec": map[string]any{"replicas": replicas}}
		if status != nil {
			m["status"] = status
		}
		return m
	}
	for name, tc := range map[string]struct {
		obj  map[string]any
		want bool
	}{
		"all ready":             {obj(int64(2), map[string]any{"readyReplicas": int64(2)}), true},
		"all ready, float":      {obj(float64(2), map[string]any{"readyReplicas": float64(2)}), true},
		"more ready than asked": {obj(int64(2), map[string]any{"readyReplicas": int64(3)}), true},
		"some ready":            {obj(int64(2), map[string]any{"readyReplicas": int64(1)}), false},
		"none ready, no field":  {obj(int64(2), map[string]any{"replicas": int64(2)}), false},
		"no status":             {obj(int64(2), nil), false},
		"zero replicas":         {obj(int64(0), nil), true},
		"no replicas":           {map[string]any{"spec": map[string]any{}, "status": map[string]any{"readyReplicas": int64(1)}}, false},
	} {
		t.Run(name, func(t *testing.T) { assertReady(t, rc, tc.obj, tc.want) })
	}
}
