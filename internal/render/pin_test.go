package render

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestPinImages(t *testing.T) {
	const (
		d1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		d2 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	)
	images := map[string]string{
		"europe-docker.pkg.dev/p/r/app":     d1,
		"europe-docker.pkg.dev/p/r/migrate": d2,
		"nginx":                             d1,
	}
	app := "europe-docker.pkg.dev/p/r/app"
	mig := "europe-docker.pkg.dev/p/r/migrate"
	tests := []struct {
		name         string
		kind         string
		init, main   string
		wantInit     string
		wantMain     string
		wantRefusals int // image-unpinned violations after pinning
	}{
		{"tag", "Deployment", "", app + ":v1", "", app + "@" + d1, 0},
		{"digest replaced", "Deployment", "", app + "@sha256:" + "9999999999999999999999999999999999999999999999999999999999999999", "", app + "@" + d1, 0},
		{"tag and digest", "Deployment", "", app + ":v1@" + d2, "", app + "@" + d1, 0},
		{"bare repo", "Deployment", "", app, "", app + "@" + d1, 0},
		{"initContainer extra image", "Deployment", mig + ":v1", app + ":v1", mig + "@" + d2, app + "@" + d1, 0},
		{"docker hub short name", "Deployment", "", "nginx:latest", "", "nginx@" + d1, 0},
		{"docker hub long name", "Deployment", "", "index.docker.io/library/nginx:1", "", "nginx@" + d1, 0},
		{"undeclared untouched and refused", "Deployment", "busybox:1", "other/app:v1", "busybox:1", "other/app:v1", 2},
		{"prefix is not a match", "Deployment", "", app + "-x:v1", "", app + "-x:v1", 1},
		{"unparseable untouched", "Deployment", "", "Not A Ref", "", "Not A Ref", 1},
		{"custom kind pod template", "Fleet", mig + ":v1", app + ":v1", mig + "@" + d2, app + "@" + d1, -1},
		{"kind without pods untouched", "ConfigMap", "", app + ":v1", "", app + ":v1", -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrs := func(init, main string) map[string]any {
				pod := map[string]any{"containers": []any{map[string]any{"name": "m", "image": main}}}
				if init != "" {
					pod["initContainers"] = []any{map[string]any{"name": "i", "image": init}}
				}
				return pod
			}
			o := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "x"}}}
			in := Input{Namespace: ns, Images: images, Custom: map[string]CustomKind{"agones.dev/v1/Fleet": {}}}
			switch tc.kind {
			case "Deployment":
				o.SetAPIVersion("apps/v1")
				o.Object["spec"] = map[string]any{"template": map[string]any{"spec": ctrs(tc.init, tc.main)}}
			case "Fleet":
				o.SetAPIVersion("agones.dev/v1")
				o.Object["spec"] = map[string]any{"template": map[string]any{"spec": map[string]any{"template": map[string]any{"spec": ctrs(tc.init, tc.main)}}}}
			default:
				o.SetAPIVersion("v1")
				o.Object["spec"] = map[string]any{"template": map[string]any{"spec": ctrs(tc.init, tc.main)}}
			}
			o.SetKind(tc.kind)
			pinImages(o, in, normalizeImages(images))

			var pod map[string]any
			switch tc.kind {
			case "Fleet":
				pod = sub(o.Object, "spec", "template", "spec", "template", "spec")
			default:
				pod = sub(o.Object, "spec", "template", "spec")
			}
			if got := pod["containers"].([]any)[0].(map[string]any)["image"]; got != tc.wantMain {
				t.Errorf("container image = %q, want %q", got, tc.wantMain)
			}
			if tc.init != "" {
				if got := pod["initContainers"].([]any)[0].(map[string]any)["image"]; got != tc.wantInit {
					t.Errorf("initContainer image = %q, want %q", got, tc.wantInit)
				}
			}
			if tc.wantRefusals >= 0 {
				n := 0
				for _, v := range validate(o, in) {
					if v.Rule == RuleImageUnpinned {
						n++
					}
				}
				if n != tc.wantRefusals {
					t.Errorf("image-unpinned violations = %d, want %d", n, tc.wantRefusals)
				}
			}
		})
	}
}

func TestRenderPinsDeclaredImage(t *testing.T) {
	in := input
	in.Images = map[string]string{"nginx": digest}
	objs, err := Render(t.Context(), loadChart(t, "tagimage"), in)
	if err != nil {
		t.Fatal(err)
	}
	pod := sub(objs[0].Object, "spec", "template", "spec")
	if got, want := pod["containers"].([]any)[0].(map[string]any)["image"], "nginx@"+digest; got != want {
		t.Errorf("image = %q, want %q", got, want)
	}
}
