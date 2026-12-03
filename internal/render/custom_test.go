package render

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

const esKey = "external-secrets.io/v1/ExternalSecret"

func rules(t *testing.T, rs ...v1.CustomKindRule) CustomKind {
	t.Helper()
	k, err := CompileCustomKind(v1.CustomKind{Kind: esKey, Rules: rs})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func rule(expr, msg string) v1.CustomKindRule {
	return v1.CustomKindRule{Expression: expr, Message: msg}
}

// externalSecret is a valid ExternalSecret; mut edits its object.
func externalSecret(mut func(m map[string]any)) *unstructured.Unstructured {
	m := map[string]any{
		"apiVersion": "external-secrets.io/v1", "kind": "ExternalSecret",
		"metadata": map[string]any{"name": "db"},
		"spec":     map[string]any{"secretStoreRef": map[string]any{"name": "shared"}},
	}
	if mut != nil {
		mut(m)
	}
	return &unstructured.Unstructured{Object: m}
}

func customInput(k CustomKind) Input {
	return Input{
		Namespace: ns, Environment: "alice", System: "team/sys",
		Preview: PreviewInput{Host: "h.preview.example.com", Domain: "preview.example.com"},
		Custom:  map[string]CustomKind{esKey: k},
	}
}

func details(v []Violation) []string {
	var out []string
	for _, x := range v {
		out = append(out, string(x.Rule)+": "+x.Detail)
	}
	return out
}

func TestValidateCustomKind(t *testing.T) {
	storeOK := rule("object.spec.secretStoreRef.name == 'shared'", "must use the shared store")
	huge := func(m map[string]any) {
		items := make([]any, 2000)
		for i := range items {
			items[i] = int64(i)
		}
		m["spec"].(map[string]any)["items"] = items
	}
	tests := []struct {
		name string
		kind CustomKind
		mut  func(m map[string]any)
		want []string // exact "rule: detail" prefixes, in order; nil: accepted
	}{
		{"allowed", rules(t, storeOK), nil, nil},
		{"rule false gives message", rules(t, storeOK), func(m map[string]any) {
			m["spec"].(map[string]any)["secretStoreRef"] = map[string]any{"name": "other"}
		}, []string{"custom-kind: must use the shared store"}},
		{"all failing rules reported", rules(t, rule("false", "first"), storeOK, rule("1 == 2", "third")), func(m map[string]any) {
			m["spec"].(map[string]any)["secretStoreRef"] = map[string]any{"name": "other"}
		}, []string{"custom-kind: first", "custom-kind: must use the shared store", "custom-kind: third"}},
		{"eval error is a violation", rules(t, rule("object.spec.missing == 'x'", "needs missing")), nil,
			[]string{"custom-kind: rule 0 (needs missing) could not be evaluated: "}},
		{"has() guards a missing field", rules(t, rule("!has(object.spec.missing)", "no missing")), nil, nil},
		{"variables bound", rules(t,
			rule("system == 'team/sys' && environment == 'alice' && object.metadata.namespace == '"+ns+"'", "vars"),
			rule("previewHost == 'h.preview.example.com' && previewDomain == 'preview.example.com'", "preview"),
			rule("'abc'.upperAscii() == 'ABC'", "strings ext"),
		), nil, nil},
		{"namespace defaulted for rules", rules(t, rule("object.metadata.namespace == '"+ns+"'", "ns")), nil, nil},
		{"foreign namespace refused", rules(t, storeOK), func(m map[string]any) {
			m["metadata"].(map[string]any)["namespace"] = "kube-system"
		}, []string{"namespace: "}},
		{"cost limit is a violation", rules(t, rule("object.spec.items.all(a, object.spec.items.all(b, a == a || b == b))", "pairs")), huge,
			[]string{"custom-kind: rule 0 (pairs) could not be evaluated: "}},
		{"apply identity deep in pod template", rules(t, rule("true", "ok")), func(m map[string]any) {
			m["spec"].(map[string]any)["template"] = map[string]any{"spec": map[string]any{"serviceAccountName": "stackyard-apply"}}
		}, []string{"apply-service-account: pods may not run as the stackyard-apply ServiceAccount (spec.template.spec.serviceAccountName)"}},
		{"apply identity in list element", rules(t, rule("true", "ok")), func(m map[string]any) {
			m["spec"].(map[string]any)["templates"] = []any{map[string]any{"serviceAccount": "stackyard-apply"}}
		}, []string{"apply-service-account: pods may not run as the stackyard-apply ServiceAccount (spec.templates[0].serviceAccount)"}},
		{"other service account allowed", rules(t, rule("true", "ok")), func(m map[string]any) {
			m["spec"].(map[string]any)["serviceAccountName"] = "app"
		}, nil},
		{"unusable refused with reason", CustomKind{Unusable: "CRD external-secrets.io is not installed"}, nil,
			[]string{"kind-not-allowed: CRD external-secrets.io is not installed"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := externalSecret(tc.mut)
			got := details(validate(o, customInput(tc.kind)))
			if len(got) != len(tc.want) {
				t.Fatalf("violations %q, want prefixes %q", got, tc.want)
			}
			for i := range got {
				if !strings.HasPrefix(got[i], tc.want[i]) {
					t.Errorf("violation %d = %q, want prefix %q", i, got[i], tc.want[i])
				}
			}
			if tc.want == nil && o.GetNamespace() != ns {
				t.Errorf("namespace %q not defaulted", o.GetNamespace())
			}
		})
	}
}

func TestValidateCustomKindVersionMismatch(t *testing.T) {
	o := externalSecret(nil)
	o.SetAPIVersion("external-secrets.io/v1beta1")
	got := validate(o, customInput(rules(t, rule("true", "ok"))))
	if len(got) != 1 || got[0].Rule != RuleKindNotAllowed {
		t.Fatalf("violations %v, want one kind-not-allowed", got)
	}
}

func TestValidateCustomKindNotInCustom(t *testing.T) {
	in := customInput(rules(t, rule("true", "ok")))
	o := externalSecret(nil)
	o.SetKind("SecretStore")
	got := validate(o, in)
	if len(got) != 1 || got[0].Rule != RuleKindNotAllowed {
		t.Fatalf("violations %v, want one kind-not-allowed", got)
	}
	if v := validate(externalSecret(nil), Input{Namespace: ns}); len(v) != 1 || v[0].Rule != RuleKindNotAllowed {
		t.Fatalf("no Custom: violations %v, want one kind-not-allowed", v)
	}
	if v := validate(externalSecret(nil), Input{Namespace: ns, Custom: map[string]CustomKind{}}); len(v) != 1 || v[0].Rule != RuleKindNotAllowed {
		t.Fatalf("empty Custom: violations %v, want one kind-not-allowed", v)
	}
}

func TestCompileCustomKindErrors(t *testing.T) {
	tests := []struct {
		name, expr, want string
	}{
		{"syntax", "object.spec ==", "rule 1"},
		{"non-bool", "object.spec", "bool"},
		{"string result", "'x'", "bool"},
		{"unknown variable", "nope == 1", "rule 1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CompileCustomKind(v1.CustomKind{Kind: esKey, Rules: []v1.CustomKindRule{rule("true", "ok"), rule(tc.expr, "m")}})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestCompileCustomKindNoRules(t *testing.T) {
	if _, err := CompileCustomKind(v1.CustomKind{Kind: esKey}); err == nil {
		t.Fatal("a kind with no rules compiled; it must fail closed")
	}
}

func TestCompileReadyErrors(t *testing.T) {
	// ready sees only object: the rule variables are not defined for it.
	for _, expr := range []string{"object.status ==", "object.status", "1 + 1", "system == 'a/b'", "environment != ''", "previewHost == ''", "previewDomain == ''"} {
		if rc, err := CompileReady(expr); err == nil || rc != nil {
			t.Errorf("CompileReady(%q) = %v, %v, want error", expr, rc, err)
		}
	}
	if rc, err := CompileReady(""); rc != nil || err != nil {
		t.Errorf("CompileReady(\"\") = %v, %v, want nil, nil", rc, err)
	}
}

func TestReady(t *testing.T) {
	cond := func(typ, status string) map[string]any {
		return map[string]any{"status": map[string]any{"conditions": []any{
			map[string]any{"type": "Synced", "status": "True"},
			map[string]any{"type": typ, "status": status},
		}}}
	}
	tests := []struct {
		name string
		expr string
		obj  map[string]any
		want bool
	}{
		{"default: no status", "", map[string]any{}, true},
		{"default: no conditions", "", map[string]any{"status": map[string]any{}}, true},
		{"default: Ready True", "", cond("Ready", "True"), true},
		{"default: Ready False", "", cond("Ready", "False"), false},
		{"default: Ready Unknown", "", cond("Ready", "Unknown"), false},
		{"default: no Ready entry", "", cond("Other", "False"), true},
		{"default: conditions not a list", "", map[string]any{"status": map[string]any{"conditions": "oops"}}, false},
		{"default: entry not a map", "", map[string]any{"status": map[string]any{"conditions": []any{"oops"}}}, false},
		{"default: conditions nil", "", map[string]any{"status": map[string]any{"conditions": nil}}, true},
		{"custom true", "object.status.phase == 'Healthy'", map[string]any{"status": map[string]any{"phase": "Healthy"}}, true},
		{"custom false", "object.status.phase == 'Healthy'", map[string]any{"status": map[string]any{"phase": "Pending"}}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rc, err := CompileReady(tc.expr)
			if err != nil {
				t.Fatal(err)
			}
			got, err := rc.Ready(tc.obj)
			if err != nil || got != tc.want {
				t.Fatalf("Ready = %v, %v, want %v", got, err, tc.want)
			}
		})
	}
	rc, _ := CompileReady("object.status.phase == 'Healthy'")
	if _, err := rc.Ready(map[string]any{}); err == nil {
		t.Error("missing field: want an evaluation error")
	}
}

func TestCustomKindRoleGrant(t *testing.T) {
	role := func(kind string, groups ...string) *unstructured.Unstructured {
		gs := make([]any, len(groups))
		for i, g := range groups {
			gs[i] = g
		}
		name := "web"
		if kind == "ClusterRole" {
			name = ns + "-web"
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "rbac.authorization.k8s.io/v1", "kind": kind,
			"metadata": map[string]any{"name": name},
			"rules":    []any{map[string]any{"apiGroups": []any{""}, "resources": []any{"pods"}, "verbs": []any{"get"}}, map[string]any{"apiGroups": gs, "resources": []any{"*"}, "verbs": []any{"create"}}},
		}}
	}
	withCustom := customInput(rules(t, rule("true", "ok")))
	withCustom.AllowRBAC = allRBAC
	noCustom := Input{Namespace: ns, AllowRBAC: allRBAC}
	tests := []struct {
		name string
		in   Input
		o    *unstructured.Unstructured
		want bool
	}{
		{"role with custom group", withCustom, role("Role", "external-secrets.io"), true},
		{"role with wildcard", withCustom, role("Role", "*"), true},
		{"role among others", withCustom, role("Role", "apps", "external-secrets.io"), true},
		{"clusterrole with custom group", withCustom, role("ClusterRole", "external-secrets.io"), true},
		{"clusterrole with wildcard", withCustom, role("ClusterRole", "*"), true},
		{"unrelated group", withCustom, role("Role", "apps"), false},
		{"no custom kinds: group fine", noCustom, role("Role", "external-secrets.io"), false},
		{"no custom kinds: wildcard fine", noCustom, role("Role", "*"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var grants []Violation
			for _, v := range validate(tc.o, tc.in) {
				if v.Rule == RuleCustomKindGrant {
					grants = append(grants, v)
				}
			}
			if (len(grants) > 0) != tc.want {
				t.Fatalf("grant violations %v, want refused=%v", grants, tc.want)
			}
			if tc.want && !strings.Contains(grants[0].Detail, "its kinds are fenced by a ChartPolicy") {
				t.Errorf("detail %q", grants[0].Detail)
			}
		})
	}
}
