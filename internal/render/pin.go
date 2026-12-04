package render

import (
	"github.com/google/go-containerregistry/pkg/name"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// normalizeImages maps each declared repository, in its canonical form, to
// "<repo>@<digest>". Entries that do not parse are skipped.
func normalizeImages(images map[string]string) map[string]string {
	out := make(map[string]string, len(images))
	for repo, digest := range images {
		if r, err := name.NewRepository(repo); err == nil {
			out[r.Name()] = repo + "@" + digest
		}
	}
	return out
}

// gvkKey is the lookup key for a kind: [group/]version/kind.
func gvkKey(gvk schema.GroupVersionKind) string {
	key := gvk.Version + "/" + gvk.Kind
	if gvk.Group != "" {
		key = gvk.Group + "/" + key
	}
	return key
}

// pinImages rewrites the image of every container and initContainer of a
// pod-carrying object (workload kinds and custom kinds) whose repository is
// declared, to <repo>@<digest>. Other images are left for validate to refuse.
func pinImages(o *unstructured.Unstructured, in Input, pinned map[string]string) {
	gvk := o.GroupVersionKind()
	key := gvkKey(gvk)
	_, workload := podSpecPath[key]
	_, custom := in.Custom[key]
	if len(pinned) > 0 && (workload || custom) {
		walkContainers(o.Object, pinned)
	}
}

// walkContainers finds the containers and initContainers lists wherever they
// nest, as walkApplySA does for service accounts.
func walkContainers(n any, pinned map[string]string) {
	switch n := n.(type) {
	case map[string]any:
		for k, c := range n {
			if list, ok := c.([]any); ok && (k == "containers" || k == "initContainers") {
				for _, item := range list {
					if ctr, ok := item.(map[string]any); ok {
						pinContainer(ctr, pinned)
					}
				}
			}
			walkContainers(c, pinned)
		}
	case []any:
		for _, c := range n {
			walkContainers(c, pinned)
		}
	}
}

func pinContainer(ctr map[string]any, pinned map[string]string) {
	img, _ := ctr["image"].(string)
	ref, err := name.ParseReference(img)
	if err != nil {
		return
	}
	if p, ok := pinned[ref.Context().Name()]; ok {
		ctr["image"] = p
	}
}
