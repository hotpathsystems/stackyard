package controller

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

// Adding the finalizer must not rewrite the spec: kubectl sends ttl "72h", and
// a full Update re-serialises it as "72h0m0s", which bumps metadata.generation
// and makes a client waiting for Ready at the generation it applied wait forever.
func TestAddingFinalizerKeepsGeneration(t *testing.T) {
	r, env := fixture(t, commitGood, nil)
	if err := k8s.Delete(t.Context(), env); err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.GroupVersion.String(), "kind": "Environment",
		"metadata": map[string]any{"name": "bob", "namespace": env.Namespace},
		"spec": map[string]any{
			"systemName": "shop", "ttl": "72h",
			"components": map[string]any{"web": map[string]any{"commit": commitGood, "imageDigest": digest}},
		},
	}}
	if err := k8s.Create(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	bob := &v1.Environment{}
	bob.Name, bob.Namespace = "bob", env.Namespace
	reconcileRaw(t, r, bob) //nolint:errcheck,gosec // only the finalizer write matters here
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(bob), bob); err != nil {
		t.Fatal(err)
	}
	if len(bob.Finalizers) == 0 {
		t.Fatal("finalizer not added")
	}
	if bob.Generation != 1 {
		t.Fatalf("generation = %d after adding the finalizer, want 1 (spec was rewritten)", bob.Generation)
	}
}
