package main

import (
	"strings"
	"testing"

	"helm.sh/helm/v4/pkg/chart/common"
	chartutil "helm.sh/helm/v4/pkg/chart/common/util"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/engine"
)

// TestChartRefusesWhatManagerRefuses keeps the chart's copy of the
// dangerousAnnotation denylist (templates/_helpers.tpl) from drifting: the
// chart must fail to render exactly for the keys the manager refuses.
func TestChartRefusesWhatManagerRefuses(t *testing.T) {
	chrt, err := loader.LoadDir("../../deploy/helm/stackyard")
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{
		"cert-manager.io/cluster-issuer", "nginx.ingress.kubernetes.io/proxy-body-size", "a.example/b", "plain",
		"nginx.ingress.kubernetes.io/configuration-snippet", "nginx.ingress.kubernetes.io/server-snippet", "snippet",
		"kubernetes.io/ingress.class", "kubernetes.io/ingress.classes",
		"traefik.ingress.kubernetes.io/router.middlewares", "traefik.ingress.kubernetes.io/router.entrypoints",
		"traefik.io/router", "traefik.ingress.kubernetes.io/service.sticky", "other.io/router.middlewares",
		"nginx.ingress.kubernetes.io/mirror-target", "nginx.ingress.kubernetes.io/mirror-host", "mirror", "x.io/amirror",
		"nginx.ingress.kubernetes.io/server-alias", "nginx.ingress.kubernetes.io/auth-url", "nginx.ingress.kubernetes.io/auth-tls-secret",
		"nginx.ingress.kubernetes.io/proxy-ssl-secret", "nginx.ingress.kubernetes.io/use-regex", "nginx.ingress.kubernetes.io/auth-type",
		"server-alias", "a/b/server-alias",
	}
	for _, k := range keys {
		t.Run(k, func(t *testing.T) {
			vals, err := chartutil.ToRenderValues(chrt, map[string]any{"preview": map[string]any{"ingressAnnotations": []any{k}}},
				common.ReleaseOptions{Name: "r", Namespace: "n", IsInstall: true, Revision: 1}, nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = new(engine.Engine).RenderWithContext(t.Context(), chrt, vals)
			if want := dangerousAnnotation(k); want != (err != nil) {
				t.Fatalf("manager refuses=%v, chart render err=%v", want, err)
			}
			if err != nil && !strings.Contains(err.Error(), "lets a team's Ingress escape its host or inject proxy config") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
