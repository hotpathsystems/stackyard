package controller

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"

	v1 "github.com/Jacobbrewer1/stackyard/api/v1alpha1"
)

// TestPresetCeilingRoles checks each examples/chartpolicy preset: its ceiling
// passes ceilingProblem and grants get/create/patch/delete on exactly the
// resource of the policy's custom kind, and the policy names that ceiling.
func TestPresetCeilingRoles(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "examples", "chartpolicy", "*.yaml"))
	if err != nil || len(files) != 3 {
		t.Fatalf("want 3 presets, got %v (%v)", files, err)
	}
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			docs := strings.Split(string(raw), "\n---\n")
			if len(docs) != 2 {
				t.Fatalf("want a ClusterRole and a ChartPolicy, got %d documents", len(docs))
			}
			var role rbacv1.ClusterRole
			var pol v1.ChartPolicy
			if err := yaml.UnmarshalStrict([]byte(docs[0]), &role); err != nil {
				t.Fatal(err)
			}
			if err := yaml.UnmarshalStrict([]byte(docs[1]), &pol); err != nil {
				t.Fatal(err)
			}
			if p := ceilingProblem(&role); p != "" {
				t.Errorf("ceilingProblem: %s", p)
			}
			if pol.Spec.CeilingClusterRole != role.Name {
				t.Errorf("policy ceiling %q, role %q", pol.Spec.CeilingClusterRole, role.Name)
			}
			if len(pol.Spec.CustomKinds) != 1 || len(role.Rules) != 1 {
				t.Fatalf("want one custom kind and one rule, got %d and %d", len(pol.Spec.CustomKinds), len(role.Rules))
			}
			r := role.Rules[0]
			if !slices.Equal(r.Verbs, []string{"get", "create", "patch", "delete"}) || len(r.APIGroups) != 1 || len(r.Resources) != 1 {
				t.Errorf("rule = %+v", r)
			}
			gvk, ok := v1.ParseCustomKind(pol.Spec.CustomKinds[0].Kind)
			if !ok || r.APIGroups[0] != gvk.Group || !strings.HasPrefix(r.Resources[0], strings.ToLower(gvk.Kind)) {
				t.Errorf("rule %+v does not match kind %v", r, pol.Spec.CustomKinds[0].Kind)
			}
		})
	}
}
