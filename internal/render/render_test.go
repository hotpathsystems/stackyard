package render

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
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

var input = Input{Environment: "alice", Namespace: ns, Image: image, System: "team/shop", Bindings: map[string]string{"postgres": "postgres-binding"}}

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
	if !bytes.Equal(got, want) {
		t.Errorf("rendered output differs from %s (run with -update):\n%s", golden, got)
	}
}

func TestRenderRejects(t *testing.T) {
	tests := []struct {
		chart string
		count int // exact number of violations
		want  []string
	}{
		{"clusterrole", 1, []string{`rbac.authorization.k8s.io/v1/ClusterRole "grab-everything": ClusterRole not allowed for System team/shop; ask your platform admin to add it to a ChartPolicy`}},
		{"hook", 1, []string{"helm hooks are not allowed"}},
		{"tagimage", 1, []string{`image "nginx:latest" is not pinned`}},
		{"hostpath", 6, []string{"hostNetwork", "hostPID", "hostIPC", `hostPath volume "root"`, "is privileged", "allows privilege escalation"}},
		{"service", 3, []string{`Service type "NodePort"`, "externalIPs", "loadBalancerIP"}},
		{"identity", 4, []string{"service-account-token", "service-account.name", "stackyard-apply ServiceAccount", "projected serviceAccountToken"}},
		{"pvc", 3, []string{"spec.volumeName", "spec.dataSource ", "spec.dataSourceRef"}},
		{"caps", 2, []string{"hostPort 80", "adds capabilities"}},
		{"foreignns", 4, []string{`metadata.namespace "kube-system"`, "ExternalName", "v1/ServiceAccount", "List kinds"}},
		// Every pod-carrying kind is checked, not just Deployments.
		{"cronjob", 1, []string{`batch/v1/CronJob "nightly": container "job" is privileged`}},
		{"jobinit", 1, []string{`batch/v1/Job "setup": container "wait" image "busybox:1.36" is not pinned`}},
		{"statefulset", 1, []string{`apps/v1/StatefulSet "db": hostPath volume "root"`}},
	}
	for _, tc := range tests {
		t.Run(tc.chart, func(t *testing.T) {
			_, err := Render(t.Context(), loadChart(t, tc.chart), input)
			var ve *ViolationsError
			if !errors.As(err, &ve) {
				t.Fatalf("err = %v, want *ViolationsError", err)
			}
			if len(ve.Violations) != tc.count {
				t.Errorf("%d violations, want exactly %d: %v", len(ve.Violations), tc.count, ve.Violations)
			}
			for _, w := range tc.want {
				if !strings.Contains(ve.Error(), w) {
					t.Errorf("violations %v missing %q", ve.Violations, w)
				}
			}
			for _, v := range ve.Violations {
				if v.Rule == "" || v.Kind == "" || v.Detail == "" {
					t.Errorf("incomplete violation %+v", v)
				}
			}
		})
	}
}

func TestGoodChartHasNoViolations(t *testing.T) {
	_, err := Render(t.Context(), loadChart(t, "good"), input)
	if err != nil {
		t.Fatalf("the good chart must render without violations: %v", err)
	}
}

func TestViolationsErrorIsCapped(t *testing.T) {
	var vs []Violation
	for i := range 25 {
		vs = append(vs, Violation{Rule: "r", Kind: "v1/Service", Name: "s" + strconv.Itoa(i), Detail: "broken"})
	}
	msg := (&ViolationsError{Violations: vs}).Error()
	if !strings.Contains(msg, `"s19"`) || strings.Contains(msg, `"s20"`) || !strings.HasSuffix(msg, "and 5 more") {
		t.Errorf("message = %q, want the first 20 and %q", msg, "and 5 more")
	}
	if got := (&ViolationsError{Violations: vs[:20]}).Error(); strings.Contains(got, "more") {
		t.Errorf("exactly 20 violations must not claim more: %q", got)
	}
	// A hostile chart cannot make the message large enough to fail the status write.
	huge := make([]Violation, 5000)
	for i := range huge {
		huge[i] = Violation{Rule: "r", Kind: "v1/Service", Name: strings.Repeat("n", 253), Detail: strings.Repeat("d", 300)}
	}
	if n := len((&ViolationsError{Violations: huge}).Error()); n > 16<<10 {
		t.Errorf("message is %d bytes", n)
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
