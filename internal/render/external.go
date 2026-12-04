package render

import (
	"errors"
	"fmt"
	"maps"
	pathpkg "path"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

// ErrLayer wraps a component whose values or template files cannot be
// layered on its chart; it is a property of the commit and the System.
var ErrLayer = errors.New("cannot layer files on the chart")

// Layer joins an external chart and the repo directory at chartPath: chart
// is the archive's files, dir the directory's. Values files from dir merge
// in order (maps deeply, anything else replaced, like helm's repeated -f),
// and files matching a templateFiles pattern join the chart as
// templates/<base name>. A pattern matching nothing is an error, so a typo
// cannot silently drop a manifest.
func Layer(chart, dir map[string][]byte, valuesFiles, templateFiles []string) (map[string][]byte, map[string]any, error) {
	files := maps.Clone(chart)
	vals := map[string]any{}
	for _, f := range valuesFiles {
		b, ok := dir[f]
		if !ok {
			return nil, nil, fmt.Errorf("%w: values file %q is not under chartPath", ErrLayer, f)
		}
		var m map[string]any
		if err := yaml.Unmarshal(b, &m); err != nil {
			return nil, nil, fmt.Errorf("%w: values file %q: %w", ErrLayer, f, err)
		}
		vals = MergeValues(vals, m)
	}
	names := slices.Sorted(maps.Keys(dir))
	for _, pat := range templateFiles {
		matched := false
		for _, name := range names {
			ok, err := pathpkg.Match(pat, name)
			if err != nil {
				return nil, nil, fmt.Errorf("%w: template pattern %q: %w", ErrLayer, pat, err)
			}
			if !ok {
				continue
			}
			matched = true
			dst := "templates/" + pathpkg.Base(name)
			if _, dup := files[dst]; dup {
				return nil, nil, fmt.Errorf("%w: %q would replace the chart's %s", ErrLayer, name, dst)
			}
			files[dst] = dir[name]
		}
		if !matched {
			return nil, nil, fmt.Errorf("%w: template pattern %q matches no file under chartPath", ErrLayer, pat)
		}
	}
	return files, vals, nil
}

// InlineValues decodes a component's inline values with the
// ${stackyard.namespace}, ${stackyard.environment}, ${stackyard.commit} and
// ${stackyard.host} (the preview host) placeholders replaced. ${stackyard.host}
// with preview off, or any other ${stackyard.*}, is an error. The replacements are DNS names and hex, so
// substituting in the JSON text cannot break its quoting.
func InlineValues(raw []byte, namespace, environment, commit, host string) (map[string]any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if host == "" && strings.Contains(string(raw), "${stackyard.host}") {
		return nil, fmt.Errorf("%w: inline values use ${stackyard.host} but preview Ingress is off (no preview domain)", ErrLayer)
	}
	r := strings.NewReplacer("${stackyard.namespace}", namespace, "${stackyard.environment}", environment, "${stackyard.commit}", commit, "${stackyard.host}", host)
	text := r.Replace(string(raw))
	if i := strings.Index(text, "${stackyard."); i >= 0 {
		return nil, fmt.Errorf("%w: inline values: unknown placeholder at %q", ErrLayer, text[i:min(len(text), i+30)])
	}
	var m map[string]any
	if err := yaml.Unmarshal([]byte(text), &m); err != nil {
		return nil, fmt.Errorf("%w: inline values: %w", ErrLayer, err)
	}
	return m, nil
}

// MergeValues returns b merged over a: nested maps merge, other values in b win.
// It is helm's own merge for repeated -f files; a and b are not modified.
func MergeValues(a, b map[string]any) map[string]any {
	out := maps.Clone(a)
	if out == nil {
		out = map[string]any{}
	}
	for k, v := range b {
		if vm, ok := v.(map[string]any); ok {
			if am, ok := out[k].(map[string]any); ok {
				out[k] = MergeValues(am, vm)
				continue
			}
		}
		out[k] = v
	}
	return out
}
