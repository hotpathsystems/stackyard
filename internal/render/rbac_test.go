package render

import (
	"errors"
	"slices"
	"strings"
	"testing"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

var allRBAC = []v1.ChartKind{"ServiceAccount", "Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding"}

func rbacChart(tpl string) map[string][]byte {
	return map[string][]byte{
		"Chart.yaml":       []byte("apiVersion: v2\nname: x\nversion: 0.1.0\n"),
		"templates/a.yaml": []byte(tpl),
	}
}

// Every rule of the ChartPolicy table, one row each. want is the exact list of
// violated rules (nil: the object is accepted).
func TestRenderRBAC(t *testing.T) {
	const (
		p   = "{{ .Values.stackyard.clusterPrefix }}" // sy-12345678-alice-
		sa  = "{kind: ServiceAccount, name: web, namespace: " + ns + "}"
		crb = "apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRoleBinding\n"
		rb  = "apiVersion: rbac.authorization.k8s.io/v1\nkind: RoleBinding\n"
		cr  = "apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\n"
	)
	tests := []struct {
		name  string
		allow []v1.ChartKind
		tpl   string
		want  []string
	}{
		{"serviceaccount ok", allRBAC, "apiVersion: v1\nkind: ServiceAccount\nmetadata: {name: web}\n", nil},
		{"serviceaccount named stackyard-apply", allRBAC, "apiVersion: v1\nkind: ServiceAccount\nmetadata: {name: stackyard-apply}\n", []string{"apply-service-account"}},
		{"role ok", allRBAC, rbacRole("web"), nil},
		{"role in another namespace", allRBAC, "apiVersion: rbac.authorization.k8s.io/v1\nkind: Role\nmetadata: {name: web, namespace: kube-system}\n", []string{"namespace"}},
		{"rolebinding to Role ok", allRBAC, rb + "metadata: {name: web}\nroleRef: {kind: Role, name: web}\nsubjects: [" + sa + "]\n", nil},
		{"rolebinding to prefixed ClusterRole ok", allRBAC, rb + "metadata: {name: web}\nroleRef: {kind: ClusterRole, name: " + p + "r}\nsubjects: [" + sa + "]\n", nil},
		{"rolebinding to foreign ClusterRole", allRBAC, rb + "metadata: {name: web}\nroleRef: {kind: ClusterRole, name: cluster-admin}\nsubjects: [" + sa + "]\n", []string{"role-ref"}},
		{"rolebinding to unprefixed ClusterRole", allRBAC, rb + "metadata: {name: web}\nroleRef: {kind: ClusterRole, name: edit}\nsubjects: [" + sa + "]\n", []string{"role-ref"}},
		{"rolebinding to bindable ClusterRole ok", allRBAC, rb + "metadata: {name: web}\nroleRef: {kind: ClusterRole, name: agones-sdk}\nsubjects: [" + sa + "]\n", nil},
		{"rolebinding to unlisted ClusterRole", allRBAC, rb + "metadata: {name: web}\nroleRef: {kind: ClusterRole, name: agones-other}\nsubjects: [" + sa + "]\n", []string{"role-ref"}},
		{"clusterrolebinding to bindable ClusterRole", allRBAC, crb + "metadata: {name: " + p + "b}\nroleRef: {kind: ClusterRole, name: agones-sdk}\nsubjects: [" + sa + "]\n", []string{"role-ref"}},
		{"rolebinding to bindable ClusterRole, foreign subject", allRBAC, rb + "metadata: {name: web}\nroleRef: {kind: ClusterRole, name: agones-sdk}\nsubjects: [{kind: User, name: mallory}]\n", []string{"subject"}},
		{"rolebinding user subject", allRBAC, rb + "metadata: {name: web}\nroleRef: {kind: Role, name: web}\nsubjects: [{kind: User, name: mallory}]\n", []string{"subject"}},
		{"rolebinding group subject", allRBAC, rb + "metadata: {name: web}\nroleRef: {kind: Role, name: web}\nsubjects: [{kind: Group, name: system:masters}]\n", []string{"subject"}},
		{"rolebinding foreign serviceaccount", allRBAC, rb + "metadata: {name: web}\nroleRef: {kind: Role, name: web}\nsubjects: [{kind: ServiceAccount, name: x, namespace: kube-system}]\n", []string{"subject"}},
		{"rolebinding reserved name stackyard-sa", allRBAC, rb + "metadata: {name: stackyard-sa}\nroleRef: {kind: Role, name: web}\nsubjects: [" + sa + "]\n", []string{"reserved-name"}},
		{"rolebinding reserved name", allRBAC, rb + "metadata: {name: stackyard-ceiling}\nroleRef: {kind: Role, name: web}\nsubjects: [" + sa + "]\n", []string{"reserved-name"}},
		{"clusterrole ok", allRBAC, cr + "metadata: {name: " + p + "r}\nrules: []\n", nil},
		{"clusterrole unprefixed", allRBAC, cr + "metadata: {name: r}\nrules: []\n", []string{"cluster-prefix"}},
		{"clusterrole with namespace is cleared", allRBAC, cr + "metadata: {name: " + p + "r, namespace: kube-system}\nrules: []\n", nil},
		{"clusterrole aggregationRule", allRBAC, cr + "metadata: {name: " + p + "r}\naggregationRule: {clusterRoleSelectors: [{matchLabels: {a: b}}]}\n", []string{"aggregation-rule"}},
		{"clusterrole aggregate-to label", allRBAC, cr + "metadata: {name: " + p + "r, labels: {rbac.authorization.k8s.io/aggregate-to-edit: \"true\"}}\nrules: []\n", []string{"aggregate-label"}},
		{"clusterrole other label ok", allRBAC, cr + "metadata: {name: " + p + "r, labels: {app: x}}\nrules: []\n", nil},
		{"clusterrolebinding ok", allRBAC, crb + "metadata: {name: " + p + "b}\nroleRef: {kind: ClusterRole, name: " + p + "r}\nsubjects: [" + sa + "]\n", nil},
		{"clusterrolebinding unprefixed", allRBAC, crb + "metadata: {name: b}\nroleRef: {kind: ClusterRole, name: " + p + "r}\nsubjects: [" + sa + "]\n", []string{"cluster-prefix"}},
		{"clusterrolebinding to cluster-admin", allRBAC, crb + "metadata: {name: " + p + "b}\nroleRef: {kind: ClusterRole, name: cluster-admin}\nsubjects: [" + sa + "]\n", []string{"role-ref"}},
		{"clusterrolebinding to a Role", allRBAC, crb + "metadata: {name: " + p + "b}\nroleRef: {kind: Role, name: " + p + "r}\nsubjects: [" + sa + "]\n", []string{"role-ref"}},
		{"clusterrolebinding user subject", allRBAC, crb + "metadata: {name: " + p + "b}\nroleRef: {kind: ClusterRole, name: " + p + "r}\nsubjects: [{kind: User, name: x}]\n", []string{"subject"}},
		{"clusterrolebinding other-namespace subject", allRBAC, crb + "metadata: {name: " + p + "b}\nroleRef: {kind: ClusterRole, name: " + p + "r}\nsubjects: [{kind: ServiceAccount, name: x, namespace: sy-99999999-bob}]\n", []string{"subject"}},
		{"clusterrolebinding reserved ceiling", allRBAC, crb + "metadata: {name: " + p + "ceiling}\nroleRef: {kind: ClusterRole, name: " + p + "r}\nsubjects: [" + sa + "]\n", []string{"reserved-name"}},
		{"clusterrolebinding reserved rbac-writer", allRBAC, crb + "metadata: {name: " + p + "rbac-writer}\nroleRef: {kind: ClusterRole, name: " + p + "r}\nsubjects: [" + sa + "]\n", []string{"reserved-name"}},
		{"clusterrolebinding without subjects", allRBAC, crb + "metadata: {name: " + p + "b}\nroleRef: {kind: ClusterRole, name: " + p + "r}\n", nil},
		{"malformed roleRef", allRBAC, crb + "metadata: {name: " + p + "b}\nroleRef: nope\n", []string{"rbac-invalid"}},
		// Kinds outside the policy.
		{"no policy: serviceaccount", nil, "apiVersion: v1\nkind: ServiceAccount\nmetadata: {name: web}\n", []string{"kind-not-allowed"}},
		{"no policy: clusterrole", nil, cr + "metadata: {name: " + p + "r}\n", []string{"kind-not-allowed"}},
		{"only serviceaccount: role refused", []v1.ChartKind{"ServiceAccount"}, rbacRole("web"), []string{"kind-not-allowed"}},
		{"only role: clusterrolebinding refused", []v1.ChartKind{"Role"}, crb + "metadata: {name: " + p + "b}\nroleRef: {kind: ClusterRole, name: " + p + "r}\n", []string{"kind-not-allowed"}},
		// A policy never allows non-RBAC cluster-scoped kinds.
		{"CRD refused whatever the policy", allRBAC, "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata: {name: x.y}\n", []string{"kind-not-allowed"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := input
			in.AllowRBAC = tc.allow
			in.BindableClusterRoles = []string{"agones-sdk"}
			objs, err := Render(t.Context(), rbacChart(tc.tpl), in)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("want accepted, got %v", err)
				}
				if len(objs) != 1 {
					t.Fatalf("objects = %d, want 1", len(objs))
				}
				return
			}
			var ve *ViolationsError
			if !errors.As(err, &ve) {
				t.Fatalf("err = %v, want *ViolationsError", err)
			}
			var got []string
			for _, v := range ve.Violations {
				got = append(got, string(v.Rule))
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("rules = %v, want %v: %v", got, tc.want, ve)
			}
		})
	}
}

func rbacRole(name string) string {
	return "apiVersion: rbac.authorization.k8s.io/v1\nkind: Role\nmetadata:\n  name: " + name + "\nrules:\n  - {apiGroups: [\"\"], resources: [pods], verbs: [get]}\n"
}

func TestRBACRefusalMessage(t *testing.T) {
	_, err := Render(t.Context(), rbacChart("apiVersion: v1\nkind: ServiceAccount\nmetadata: {name: web}\n"), input)
	want := "ServiceAccount not allowed for System team/shop; ask your platform admin to add it to a ChartPolicy"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

func TestClusterPrefixValue(t *testing.T) {
	in := input
	in.AllowRBAC = allRBAC
	tpl := "apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata:\n  name: {{ .Values.stackyard.clusterPrefix | default \"\" }}r\n"
	objs, err := Render(t.Context(), rbacChart(tpl), in)
	if err != nil {
		t.Fatal(err)
	}
	if got := objs[0].GetName(); got != ns+"-r" {
		t.Errorf("name = %q, want %q", got, ns+"-r")
	}
	if objs[0].GetNamespace() != "" {
		t.Errorf("cluster-scoped object must have no namespace, got %q", objs[0].GetNamespace())
	}
}

// Without a ChartPolicy entry the same binding is refused.
func TestRenderRBACBindableNeedsPolicy(t *testing.T) {
	tpl := "apiVersion: rbac.authorization.k8s.io/v1\nkind: RoleBinding\nmetadata: {name: web}\nroleRef: {kind: ClusterRole, name: agones-sdk}\nsubjects: [{kind: ServiceAccount, name: web, namespace: " + ns + "}]\n"
	in := input
	in.AllowRBAC = allRBAC
	var ve *ViolationsError
	if _, err := Render(t.Context(), rbacChart(tpl), in); !errors.As(err, &ve) || len(ve.Violations) != 1 || ve.Violations[0].Rule != RuleRoleRef {
		t.Fatalf("err = %v, want one role-ref violation", err)
	}
}
