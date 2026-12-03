package controller

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/deps"
	"github.com/hotpathsystems/stackyard/internal/deps/postgres"
)

// With the real postgres provider and no CloudNativePG CRDs in the cluster
// (as in envtest), the environment waits with OperatorMissing and deploys nothing.
func TestOperatorMissingWithoutCNPGCRDs(t *testing.T) {
	r, env := fixture(t, commitGood, withDep(t, "pg-stub", ""))
	r.Providers = deps.Registry{v1.DependencyTypePostgres: &postgres.Provider{Client: k8s, Reader: k8s}}
	got, res, err := reconcileOnce(t, r, env)
	if err != nil || res.RequeueAfter <= 0 {
		t.Fatalf("err = %v, requeue = %v, want a slow requeue", err, res.RequeueAfter)
	}
	c := wantCond(t, got, CondDependenciesReady, metav1.ConditionFalse, "OperatorMissing")
	if !strings.Contains(c.Message, "CloudNativePG") {
		t.Errorf("message = %q, want it to name the operator", c.Message)
	}
	wantCond(t, got, CondReady, metav1.ConditionFalse, "OperatorMissing")
	if got.Status.Namespace != "" {
		t.Errorf("namespace %q created", got.Status.Namespace)
	}
}
