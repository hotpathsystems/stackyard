package render

import (
	"errors"
	"testing"
)

// A shared chart with no stackyard awareness: the image comes from values,
// as in most organisation-wide "common" charts.
var commonChart = map[string][]byte{
	"Chart.yaml":  []byte("apiVersion: v2\nname: common\nversion: 0.1.0\n"),
	"values.yaml": []byte("replicas: 3\nimage: {repository: unset, tag: unset}\nenv: [{name: A, value: chart}]\n"),
	"templates/cm.yaml": []byte(`apiVersion: v1
kind: ConfigMap
metadata: {name: cfg}
data:
  replicas: {{ .Values.replicas | quote }}
  image: "{{ .Values.image.repository }}:{{ .Values.image.tag }}"
  env: {{ toJson .Values.env | quote }}
  spiffe: {{ .Values.spiffe | quote }}
  stackyardNS: {{ .Values.stackyard.namespace | quote }}
`),
}

func TestLayerRendersAnExternalChart(t *testing.T) {
	dir := map[string][]byte{
		"values.yaml":            []byte("replicas: 2\nimage: {repository: ghcr.io/acme/web}\n"),
		"dev.yaml":               []byte("replicas: 1\nenv: [{name: B, value: dev}]\n"),
		"raw_dev_extra.yaml":     []byte("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: extra}\n"),
		"raw_prd_ignored.yaml":   []byte("apiVersion: v1\nkind: Secret\nmetadata: {name: prd}\n"),
		"templates/unused.yaml":  []byte("not: rendered\n"),
		"nested/raw_dev_no.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: nested}\n"),
	}
	files, vals, err := Layer(commonChart, dir, []string{"values.yaml", "dev.yaml"}, []string{"raw_dev_*.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	inline, err := InlineValues([]byte(`{"image":{"tag":"${stackyard.commit}"},"spiffe":"spiffe://td/ns/${stackyard.namespace}/sa/x","host":"p-${stackyard.host}","stackyard":{"namespace":"forged"}}`), ns, "alice", "abc123", previewHost)
	if err != nil {
		t.Fatal(err)
	}
	if inline["host"] != "p-"+previewHost {
		t.Errorf("host = %v, want ${stackyard.host} replaced by the preview host", inline["host"])
	}
	in := input
	in.Values = MergeValues(vals, inline)
	objs, err := Render(t.Context(), files, in)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]map[string]any{}
	for _, o := range objs {
		d, _ := o.Object["data"].(map[string]any)
		got[o.GetName()] = d
	}
	if _, ok := got["extra"]; len(got) != 2 || !ok {
		t.Fatalf("rendered %v, want cfg plus the raw_dev_ template (not raw_prd_, not nested)", got)
	}
	cfg := got["cfg"]
	for k, want := range map[string]string{
		"replicas":    "1",                              // dev.yaml over values.yaml over the chart
		"image":       "ghcr.io/acme/web:abc123",        // maps merge across files and inline values
		"env":         `[{"name":"B","value":"dev"}]`,   // lists are replaced, as helm -f does
		"spiffe":      "spiffe://td/ns/" + ns + "/sa/x", // placeholder replaced
		"stackyardNS": ns,                               // a System cannot forge the stackyard key
	} {
		if cfg[k] != want {
			t.Errorf("%s = %v, want %q", k, cfg[k], want)
		}
	}
}

func TestInlineValuesPlaceholderErrors(t *testing.T) {
	for name, tc := range map[string]struct{ raw, host string }{
		"host with preview off": {`{"s":"p-${stackyard.host}"}`, ""},
		"typo in the name":      {`{"s":"${stackyard.hostt}"}`, "h.example.com"},
		"unknown placeholder":   {`{"s":"${stackyard.nope}"}`, "h.example.com"},
		"typo with others fine": {`{"a":"${stackyard.namespace}","b":"${stackyard.commt}"}`, "h.example.com"},
	} {
		if _, err := InlineValues([]byte(tc.raw), ns, "e", "c", tc.host); !errors.Is(err, ErrLayer) {
			t.Errorf("%s: err = %v, want ErrLayer", name, err)
		}
	}
	// No host placeholder: preview off is fine.
	if _, err := InlineValues([]byte(`{"s":"${stackyard.namespace}"}`), ns, "e", "c", ""); err != nil {
		t.Errorf("preview off without the host placeholder: %v", err)
	}
}

func TestInlineValuesAllPlaceholders(t *testing.T) {
	got, err := InlineValues([]byte(`{"v":"${stackyard.namespace}|${stackyard.environment}|${stackyard.commit}|${stackyard.host}"}`), "ns-1", "env-2", "abc3", "host-4.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if want := "ns-1|env-2|abc3|host-4.example.com"; got["v"] != want {
		t.Errorf("v = %v, want %q", got["v"], want)
	}
}

func TestLayerRefusals(t *testing.T) {
	dir := map[string][]byte{"values.yaml": []byte("a: 1\n"), "bad.yaml": []byte("a: [\n"), "raw_x.yaml": []byte("x"), "cm.yaml": []byte("x")}
	chart := map[string][]byte{"Chart.yaml": []byte("name: c\n"), "templates/cm.yaml": []byte("x")}
	for name, tc := range map[string]struct{ values, templates []string }{
		"missing values file":   {values: []string{"dev.yaml"}},
		"bad values YAML":       {values: []string{"bad.yaml"}},
		"pattern matching none": {templates: []string{"raw_dev_*.yaml"}},
		"bad pattern":           {templates: []string{"raw_["}},
		"shadows a template":    {templates: []string{"cm.yaml"}},
	} {
		if _, _, err := Layer(chart, dir, tc.values, tc.templates); !errors.Is(err, ErrLayer) {
			t.Errorf("%s: err = %v, want ErrLayer", name, err)
		}
	}
	if _, err := InlineValues([]byte(`{"a":`), ns, "e", "c", ""); !errors.Is(err, ErrLayer) {
		t.Errorf("bad inline values: err = %v, want ErrLayer", err)
	}
}
