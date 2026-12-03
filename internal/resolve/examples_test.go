package resolve

import (
	"os"
	"path/filepath"
	"testing"

	"sigs.k8s.io/yaml"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

// Every example Environment must decode and name only components and
// dependencies its System defines (Resolve refuses the rest). The workflow
// example's ${PR} and ${SHA} are filled in the way envsubst would.
func TestExampleEnvironmentsMatchTheirSystems(t *testing.T) {
	systems := map[string]*v1.System{}
	sysFiles, _ := filepath.Glob("../../examples/*/system.yaml")
	for _, f := range sysFiles {
		s := &v1.System{}
		decode(t, f, s, nil)
		systems[s.Name] = s
	}
	envFiles, _ := filepath.Glob("../../examples/*/environment.yaml")
	if len(envFiles) == 0 {
		t.Fatal("no example Environments found")
	}
	vars := map[string]string{"PR": "7", "SHA": c1}
	for _, f := range envFiles {
		t.Run(filepath.Base(filepath.Dir(f)), func(t *testing.T) {
			e := &v1.Environment{}
			decode(t, f, e, vars)
			s, ok := systems[e.Spec.SystemName]
			if !ok {
				t.Fatalf("no example System %q", e.Spec.SystemName)
			}
			var comps, deps []string
			for _, c := range s.Spec.Components {
				comps = append(comps, c.Name)
			}
			for _, d := range s.Spec.Dependencies {
				deps = append(deps, d.Name)
			}
			if u := unknown("", e.Spec.Components, comps, nil); u != nil {
				t.Errorf("components %q not in System %q %q", u, s.Name, comps)
			}
			if u := unknown("", e.Spec.Dependencies, deps, nil); u != nil {
				t.Errorf("dependencies %q not in System %q %q", u, s.Name, deps)
			}
		})
	}
}

func decode(t *testing.T, file string, obj any, vars map[string]string) {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	s := os.Expand(string(b), func(k string) string { return vars[k] })
	if err := yaml.UnmarshalStrict([]byte(s), obj); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
}
