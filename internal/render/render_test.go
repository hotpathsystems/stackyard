package render

import (
	"context"
	"errors"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

var update = flag.Bool("update", false, "rewrite golden files")

const (
	ns     = "sy-12345678-alice"
	digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	image  = "ghcr.io/acme/web@" + digest
)

var input = Input{Environment: "alice", Namespace: ns, Image: image, Bindings: map[string]string{"postgres": "postgres-binding"}}

// loadChart reads testdata/charts/<name> into memory, adding a minimal
// Chart.yaml when the directory has none.
func loadChart(t *testing.T, name string) map[string][]byte {
	t.Helper()
	root := filepath.Join("testdata", "charts", name)
	files := map[string][]byte{"Chart.yaml": []byte("apiVersion: v2\nname: " + name + "\nversion: 0.1.0\n")}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(root, p)
		files[filepath.ToSlash(rel)] = b
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestRenderGolden(t *testing.T) {
	objs, err := Render(t.Context(), loadChart(t, "good"), input)
	if err != nil {
		t.Fatal(err)
	}
	var got []byte
	for _, o := range objs {
		if o.GetNamespace() != ns {
			t.Errorf("%s/%s namespace = %q, want defaulted to %q", o.GetKind(), o.GetName(), o.GetNamespace(), ns)
		}
		b, err := yaml.Marshal(o.Object)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, "---\n"...)
		got = append(got, b...)
	}
	golden := filepath.Join("testdata", "good.golden.yaml")
	if *update {
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("rendered output differs from %s (run with -update):\n%s", golden, got)
	}
}

func TestRenderRejects(t *testing.T) {
	tests := []struct {
		chart string
		want  []string
	}{
		{"clusterrole", []string{`rbac.authorization.k8s.io/v1/ClusterRole "grab-everything": kind is not allowed`}},
		{"hook", []string{"helm hooks are not allowed"}},
		{"tagimage", []string{`image "nginx:latest" is not pinned`}},
		{"hostpath", []string{"hostNetwork", "hostPID", "hostIPC", `hostPath volume "root"`, "is privileged", "allows privilege escalation"}},
		{"service", []string{`Service type "NodePort"`, "externalIPs", "loadBalancerIP"}},
		{"identity", []string{"service-account-token", "service-account.name", "stackyard-apply ServiceAccount", "projected serviceAccountToken"}},
		{"pvc", []string{"spec.volumeName", "spec.dataSource ", "spec.dataSourceRef"}},
		{"caps", []string{"hostPort 80", "adds capabilities"}},
		{"foreignns", []string{`metadata.namespace "kube-system"`, "ExternalName", "v1/ServiceAccount", "List kinds"}},
	}
	for _, tc := range tests {
		t.Run(tc.chart, func(t *testing.T) {
			_, err := Render(t.Context(), loadChart(t, tc.chart), input)
			var ve *ViolationsError
			if !errors.As(err, &ve) {
				t.Fatalf("err = %v, want *ViolationsError", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(ve.Error(), w) {
					t.Errorf("violations %q missing %q", ve.Violations, w)
				}
			}
		})
	}
}

func TestRenderErrors(t *testing.T) {
	chart := func(tpl string) map[string][]byte {
		return map[string][]byte{
			"Chart.yaml":          []byte("apiVersion: v2\nname: x\nversion: 0.1.0\n"),
			"templates/a.yaml":    []byte(tpl),
			"templates/NOTES.txt": []byte("ignored {{ .Release.Name }}"),
		}
	}
	tests := []struct{ name, tpl, want string }{
		{"template error", `{{ fail "boom" }}`, "boom"},
		{"duplicate keys", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n  name: b\n", "decode document"},
		{"no chart metadata", "", "load chart"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			files := chart(tc.tpl)
			if tc.name == "no chart metadata" {
				delete(files, "Chart.yaml")
			}
			_, err := Render(t.Context(), files, input)
			var ve *ViolationsError
			if err == nil || errors.As(err, &ve) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want non-violation error containing %q", err, tc.want)
			}
		})
	}
}

func TestRenderContextEnded(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := Render(ctx, loadChart(t, "good"), input)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled (retryable, not a chart fault)", err)
	}
}

func TestRenderSizeCap(t *testing.T) {
	files := map[string][]byte{
		"Chart.yaml":       []byte("apiVersion: v2\nname: x\nversion: 0.1.0\n"),
		"templates/a.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\ndata:\n  k: {{ repeat 1100000 \"x\" | quote }}\n"),
	}
	_, err := Render(t.Context(), files, input)
	if err == nil || !strings.Contains(err.Error(), "size cap") {
		t.Fatalf("err = %v, want size cap", err)
	}
}
