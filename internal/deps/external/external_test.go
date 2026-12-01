package external

import (
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/Jacobbrewer1/stackyard/api/v1alpha1"
	"github.com/Jacobbrewer1/stackyard/internal/deps"
)

func class(egress ...v1.ExternalEgress) v1.DependencyClass {
	return v1.DependencyClass{Spec: v1.DependencyClassSpec{
		Type:     v1.DependencyTypeExternal,
		External: &v1.ExternalClassSpec{SecretName: "staging-db", SecretNamespace: "stackyard-system", Egress: egress},
	}}
}

func secret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "staging-db", Namespace: "stackyard-system"}, Data: data}
}

func TestProvisionCopiesSecretData(t *testing.T) {
	src := secret(map[string][]byte{"uri": []byte("postgres://x"), "password": []byte("p")})
	p := &Provider{Reader: fake.NewClientBuilder().WithObjects(src).Build()}

	b, err := p.Provision(t.Context(), deps.Request{Class: class()})
	if err != nil || !b.Ready {
		t.Fatalf("Provision = %+v, %v; want Ready", b, err)
	}
	if len(b.Data) != 2 || string(b.Data["uri"]) != "postgres://x" || string(b.Data["password"]) != "p" {
		t.Errorf("Data = %v", b.Data)
	}
	// The result must not alias the source object.
	b.Data["uri"][0] = 'X'
	if string(src.Data["uri"]) != "postgres://x" {
		t.Error("Data aliases the source Secret")
	}
}

func TestProvisionFailures(t *testing.T) {
	tests := []struct {
		name string
		objs []*corev1.Secret
	}{
		{"missing secret", nil},
		{"empty secret", []*corev1.Secret{secret(nil)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := fake.NewClientBuilder()
			for _, o := range tc.objs {
				b.WithObjects(o)
			}
			p := &Provider{Reader: b.Build()}
			var de *deps.Error
			if _, err := p.Provision(t.Context(), deps.Request{Class: class()}); !errors.As(err, &de) || de.Reason != deps.ReasonDependencyFailed {
				t.Errorf("Provision err = %v, want DependencyFailed", err)
			}
			if err := p.Preflight(t.Context(), class()); !errors.As(err, &de) || de.Reason != deps.ReasonDependencyFailed {
				t.Errorf("Preflight err = %v, want DependencyFailed", err)
			}
		})
	}
}

func TestExistingIsEmpty(t *testing.T) {
	if got, err := (&Provider{}).Existing(t.Context(), deps.Request{Class: class()}); err != nil || len(got) != 0 {
		t.Fatalf("Existing = %v, %v", got, err)
	}
}

func TestDeprovisionIsNoop(t *testing.T) {
	if err := (&Provider{}).Deprovision(t.Context(), deps.Request{Class: class()}); err != nil {
		t.Fatal(err)
	}
}

func TestEgress(t *testing.T) {
	got := (&Provider{}).Egress(class(v1.ExternalEgress{CIDR: "10.1.0.0/16", Ports: []int32{5432, 6432}}))
	if len(got) != 1 || got[0].To[0].IPBlock.CIDR != "10.1.0.0/16" || len(got[0].Ports) != 2 || got[0].Ports[1].Port.IntValue() != 6432 {
		t.Fatalf("Egress = %+v", got)
	}
	if n := len((&Provider{}).Egress(class())); n != 0 {
		t.Errorf("no egress configured: got %d rules", n)
	}
}
