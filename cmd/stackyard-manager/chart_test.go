package main

import (
	"strings"
	"testing"

	"helm.sh/helm/v4/pkg/chart/common"
	chartutil "helm.sh/helm/v4/pkg/chart/common/util"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/engine"
)

const chartDir = "../../deploy/helm/stackyard"

// TestChartRefusesWhatManagerRefuses keeps the chart's copy of the
// dangerousAnnotation denylist (templates/manager.yaml) from drifting: the
// chart must fail to render exactly for the keys the manager refuses.
func TestChartRefusesWhatManagerRefuses(t *testing.T) {
	chrt, err := loader.LoadDir(chartDir)
	if err != nil {
		t.Fatal(err)
	}
	// Rows for the substring and prefix rules; exact names come from dangerousNames.
	keys := []string{
		"cert-manager.io/cluster-issuer", "a.example/b", "plain",
		"nginx.ingress.kubernetes.io/configuration-snippet", "snippet", "Snippet",
		"kubernetes.io/ingress.class", "kubernetes.io/ingress.classes",
		"traefik.ingress.kubernetes.io/router.middlewares", "traefik.ingress.kubernetes.io/service.sticky", "other.io/router.middlewares",
		"nginx.ingress.kubernetes.io/mirror-target", "mirror", "x.io/amirror",
		"x.io/SERVER-ALIAS", "nginx.ingress.kubernetes.io/auth-url ", " snippet",
	}
	for _, n := range dangerousNames {
		keys = append(keys, "x.io/"+n, "x.io/"+n+"-suffix")
	}
	for _, k := range keys {
		t.Run(k, func(t *testing.T) {
			err := renderWith(t, chrt, []any{k})
			// Whitespace is refused by the schema (the manager's IsQualifiedName rejects it too).
			want := dangerousAnnotation(k) || k != strings.TrimSpace(k)
			if want != (err != nil) {
				t.Fatalf("manager refuses=%v, chart render err=%v", want, err)
			}
			if dangerousAnnotation(k) && k == strings.TrimSpace(k) && !strings.Contains(err.Error(), "lets a team's Ingress escape its host or inject proxy config") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestChartRendersEmptyAnnotations(t *testing.T) {
	chrt, err := loader.LoadDir(chartDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := renderWith(t, chrt, []any{}); err != nil {
		t.Fatal(err)
	}
}

func renderWith(t *testing.T, chrt *chart.Chart, annotations []any) error {
	t.Helper()
	vals, err := chartutil.ToRenderValues(chrt, map[string]any{"preview": map[string]any{"ingressAnnotations": annotations}},
		common.ReleaseOptions{Name: "r", Namespace: "n", IsInstall: true, Revision: 1}, nil)
	if err != nil {
		return err
	}
	_, err = new(engine.Engine).RenderWithContext(t.Context(), chrt, vals)
	return err
}
