package controller

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/apply"
	"github.com/hotpathsystems/stackyard/internal/github"
)

const (
	commitExternal = "9999999999999999999999999999999999999999"
	initRepo       = "ghcr.io/acme/web-migrations"
	initDigest     = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// repoDigests answers a registry lookup by repository, ignoring the tag.
type repoDigests map[string]string

func (f repoDigests) Digest(_ context.Context, ref string) (string, error) {
	repo, _, _ := strings.Cut(ref, ":")
	return f[repo], nil
}

const externalChartTemplate = `apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
spec:
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      initContainers:
        - {name: init, image: "{{ .Values.initRepo }}:v1"}
      containers:
        - {name: web, image: "{{ .Values.image.repository }}:{{ .Values.image.tag }}"}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: cfg}
data:
  namespace: {{ .Values.where | quote }}
  commit: {{ .Values.image.tag | quote }}
  host: {{ .Values.hostSuffix | default "" | quote }}
`

// externalChartServer serves the external chart archive over TLS.
func externalChartServer(t *testing.T) *httptest.Server {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, data := range map[string]string{
		"common/Chart.yaml":              "apiVersion: v2\nname: common\nversion: 0.1.0\n",
		"common/templates/workload.yaml": externalChartTemplate,
	} {
		_ = tw.WriteHeader(&tar.Header{Name: name, Size: int64(len(data)), Mode: 0o644, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte(data))
	}
	_ = tw.Close()
	_ = gz.Close()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(buf.Bytes()) }))
	t.Cleanup(srv.Close)

	return srv
}

func TestReconcileExternalChart(t *testing.T) {
	srv := externalChartServer(t)

	// The repo's chartPath holds only the values file; the chart is the archive.
	charts.set(commitExternal, map[string][]byte{
		"Chart.yaml":  []byte("apiVersion: v2\nname: web\nversion: 0.1.0\n"),
		"values.yaml": []byte("image: {repository: ghcr.io/acme/web, tag: unset}\ninitRepo: " + initRepo + "\n"),
	})
	r, env := fixture(t, commitExternal, func(s *v1.System, _ *v1.Environment) {
		c := &s.Spec.Components[0]
		c.Chart = &v1.ExternalChart{URL: srv.URL + "/charts/common-1.tgz", ValuesFiles: []string{"values.yaml"}}
		c.ExtraImages = []string{initRepo}
		c.Values = &apiextensionsv1.JSON{Raw: []byte(`{"where":"${stackyard.namespace}","image":{"tag":"${stackyard.commit}"}}`)}
	})
	r.Archives = &github.ArchiveClient{HTTP: srv.Client(), Allowed: []string{srv.URL + "/charts/"}}
	r.Images = repoDigests{initRepo: initDigest}

	got, _, err := reconcileOnce(t, r, env)
	if err != nil {
		t.Fatal(err)
	}
	wantCond(t, got, CondDeployed, metav1.ConditionTrue, "Applied")
	ns := got.Status.Namespace

	var dep appsv1.Deployment
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "web"}, &dep); err != nil {
		t.Fatal(err)
	}
	if c := dep.Spec.Template.Spec.Containers[0].Image; c != "ghcr.io/acme/web@"+digest {
		t.Errorf("container image = %q, want the component image pinned to its digest", c)
	}
	if c := dep.Spec.Template.Spec.InitContainers[0].Image; c != initRepo+"@"+initDigest {
		t.Errorf("initContainer image = %q, want the extra image pinned to its digest", c)
	}
	var cm corev1.ConfigMap
	if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "cfg"}, &cm); err != nil {
		t.Fatal(err)
	}
	if cm.Data["namespace"] != ns || cm.Data["commit"] != commitExternal {
		t.Errorf("configmap data = %v, want namespace %q and commit %q substituted", cm.Data, ns, commitExternal)
	}
	var inv []string
	for _, ref := range got.Status.Inventory {
		inv = append(inv, ref.Kind+"/"+ref.Name)
	}
	slices.Sort(inv)
	if !slices.Equal(inv, []string{"ConfigMap/cfg", "Deployment/web"}) {
		t.Errorf("inventory = %v, want the Deployment and the ConfigMap", inv)
	}
}

// ${stackyard.host} in a component's values reaches the rendered objects as the
// preview host; with preview off it is refused, not silently emptied.
func TestExternalChartHostPlaceholder(t *testing.T) {
	srv := externalChartServer(t)
	for name, preview := range map[string]*apply.Preview{
		"preview on":  {Domain: "preview.test", Class: "nginx", ControllerNamespace: "ingress-nginx", ControllerPodLabels: map[string]string{"a": "b"}},
		"preview off": nil,
	} {
		t.Run(name, func(t *testing.T) {
			charts.set(commitExternal, map[string][]byte{
				"Chart.yaml":  []byte("apiVersion: v2\nname: web\nversion: 0.1.0\n"),
				"values.yaml": []byte("image: {repository: ghcr.io/acme/web, tag: unset}\ninitRepo: " + initRepo + "\n"),
			})
			r, env := fixture(t, commitExternal, func(s *v1.System, _ *v1.Environment) {
				c := &s.Spec.Components[0]
				c.Chart = &v1.ExternalChart{URL: srv.URL + "/charts/common-1.tgz", ValuesFiles: []string{"values.yaml"}}
				c.ExtraImages = []string{initRepo}
				c.Values = &apiextensionsv1.JSON{Raw: []byte(`{"hostSuffix":"${stackyard.host}"}`)}
			})
			r.Archives = &github.ArchiveClient{HTTP: srv.Client(), Allowed: []string{srv.URL + "/charts/"}}
			r.Images = repoDigests{initRepo: initDigest}
			r.Applier.Preview = preview

			got, _, err := reconcileOnce(t, r, env)
			if preview == nil {
				if err == nil {
					wantCond(t, got, CondDeployed, metav1.ConditionFalse, ReasonChartRejected)
				}
				if c := condOf(got, CondDeployed); c == nil || !strings.Contains(c.Message, "preview Ingress is off") {
					t.Fatalf("Deployed = %+v, err %v; want the preview-off placeholder error", c, err)
				}
				return
			}
			wantCond(t, got, CondDeployed, metav1.ConditionTrue, ReasonApplied)
			var cm corev1.ConfigMap
			if err := k8s.Get(t.Context(), types.NamespacedName{Namespace: got.Status.Namespace, Name: "cfg"}, &cm); err != nil {
				t.Fatal(err)
			}
			if want := apply.PreviewLabel(got.Status.Namespace) + ".preview.test"; cm.Data["host"] != want {
				t.Errorf("host = %q, want %q", cm.Data["host"], want)
			}
		})
	}
}
