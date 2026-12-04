// Package render renders a chart client-side with the Helm v4 SDK and
// validates the result against stackyard's guardrails.
package render

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"helm.sh/helm/v4/pkg/chart/common"
	chartutil "helm.sh/helm/v4/pkg/chart/common/util"
	"helm.sh/helm/v4/pkg/chart/loader/archive"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/engine"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

const (
	renderTimeout    = 10 * time.Second
	maxManifestBytes = 1 << 20
	maxTotalBytes    = 4 << 20
)

// Input is the stackyard values contract injected into every chart.
type Input struct {
	Environment string
	Namespace   string
	Image       string // <repository>@<digest>
	// Images maps each declared repository (primary and extra images) to its
	// digest. Render pins the containers of these repositories.
	Images   map[string]string
	Bindings map[string]string // dependency name -> Secret name
	// Values are merged over the chart's defaults (values files, then inline
	// values); the stackyard key is always stackyard's own.
	Values map[string]any
	// System is "<namespace>/<name>" for refusal messages; AllowRBAC the RBAC
	// kinds the System's ChartPolicies allow (none: the v0.1 allowlist only).
	System    string
	AllowRBAC []v1.ChartKind
	// Preview allows one Ingress host per environment; zero means no Ingress.
	Preview PreviewInput
	// Custom are the ChartPolicy custom kinds, keyed by "group/version/Kind".
	Custom map[string]CustomKind
	// BindableClusterRoles are existing ClusterRoles a RoleBinding may reference.
	BindableClusterRoles []string
}

// PreviewInput is the cluster's preview Ingress fence for one environment.
type PreviewInput struct {
	Host        string              // the only host the environment may claim; "" turns Ingress off
	Class       string              // required spec.ingressClassName
	Annotations []string            // the exact annotation keys an Ingress may carry
	Domain      string              // the preview domain; "" when previews are off
	Subdomains  bool                // also allow <one DNS label>.Host
	Pinned      map[string][]string // key -> the exact values an Ingress may carry for it (compared trimmed)
	Prefixes    bool                // also allow <p>-<label>.<domain>, Host being <label>.<domain>
}

// maxShownViolations bounds Error() so a condition message stays far below
// the 32 KiB API limit however broken the chart is.
const maxShownViolations = 20

// ViolationsError lists every guardrail the rendered output broke.
type ViolationsError struct{ Violations []Violation }

// Error lists the first maxShownViolations violations and counts the rest.
func (e *ViolationsError) Error() string {
	shown := e.Violations[:min(len(e.Violations), maxShownViolations)]
	parts := make([]string, len(shown))
	for i, v := range shown {
		parts[i] = v.String()
	}
	msg := "render rejected: " + strings.Join(parts, "; ")
	if more := len(e.Violations) - len(shown); more > 0 {
		msg += fmt.Sprintf("; and %d more", more)
	}
	return msg
}

// Render renders the chart in files (path relative to the chart root) and
// returns the validated objects, with metadata.namespace defaulted to
// in.Namespace. It uses no cluster config, so `lookup` returns empty. Any
// guardrail violation yields a *ViolationsError listing all of them. If ctx
// ends or the render timeout elapses the returned error wraps ctx.Err(), which
// callers should treat as retryable rather than as a chart fault.
func Render(ctx context.Context, files map[string][]byte, in Input) ([]*unstructured.Unstructured, error) {
	ctx, cancel := context.WithTimeout(ctx, renderTimeout)
	defer cancel()
	var bf []*archive.BufferedFile
	for name, data := range files {
		bf = append(bf, &archive.BufferedFile{Name: name, Data: data})
	}
	chrt, err := loader.LoadFiles(bf)
	if err != nil {
		return nil, fmt.Errorf("load chart: %w", err)
	}
	bindings := map[string]any{}
	for k, v := range in.Bindings {
		bindings[k] = v
	}
	overlay := maps.Clone(in.Values)
	if overlay == nil {
		overlay = map[string]any{}
	}
	overlay["stackyard"] = map[string]any{
		"environment":  in.Environment,
		"namespace":    in.Namespace,
		"image":        in.Image,
		"bindings":     bindings,
		"host":         in.Preview.Host, // "" when preview Ingress is off: guard ingress.yaml on it
		"ingressClass": in.Preview.Class,
		// Charts name cluster-scoped objects {{ .Values.stackyard.clusterPrefix | default "" }}<name>.
		"clusterPrefix": in.Namespace + "-",
	}
	vals, err := chartutil.ToRenderValues(chrt, overlay, common.ReleaseOptions{Name: in.Environment, Namespace: in.Namespace, IsInstall: true, Revision: 1}, nil)
	if err != nil {
		return nil, fmt.Errorf("compute values: %w", err)
	}
	out, err := new(engine.Engine).RenderWithContext(ctx, chrt, vals)
	if err != nil {
		if ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
		return nil, fmt.Errorf("render chart: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("render chart: %w", err)
	}

	names := make([]string, 0, len(out))
	for n := range out {
		names = append(names, n)
	}
	slices.Sort(names)

	var (
		objs       []*unstructured.Unstructured
		violations []Violation
		total      int
	)
	pinned := normalizeImages(in.Images)
	for _, n := range names {
		if !strings.HasSuffix(n, ".yaml") && !strings.HasSuffix(n, ".yml") {
			continue // NOTES.txt etc.
		}
		total += len(out[n])
		if len(out[n]) > maxManifestBytes || total > maxTotalBytes {
			return nil, fmt.Errorf("%s: rendered output exceeds the size cap (%d bytes per manifest, %d total)", n, maxManifestBytes, maxTotalBytes)
		}
		docs, err := decode(out[n])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", n, err)
		}
		for _, o := range docs {
			pinImages(o, in, pinned)
			violations = append(violations, validate(o, in)...)
			objs = append(objs, o)
		}
	}
	if len(violations) > 0 {
		return nil, &ViolationsError{Violations: violations}
	}
	return objs, nil
}

// decode splits a multi-document manifest and strictly decodes each document
// (duplicate keys are errors). Empty documents are skipped.
func decode(manifest string) ([]*unstructured.Unstructured, error) {
	r := k8syaml.NewYAMLReader(bufio.NewReader(strings.NewReader(manifest)))
	var objs []*unstructured.Unstructured
	for {
		doc, err := r.Read()
		if errors.Is(err, io.EOF) {
			return objs, nil
		}
		if err != nil {
			return nil, fmt.Errorf("split documents: %w", err)
		}
		if len(bytes.TrimSpace(doc)) == 0 {
			continue
		}
		var m map[string]any
		if err := yaml.UnmarshalStrict(doc, &m); err != nil {
			return nil, fmt.Errorf("decode document: %w", err)
		}
		if len(m) == 0 {
			continue
		}
		objs = append(objs, &unstructured.Unstructured{Object: m})
	}
}
