// Package external provides dependencies whose connection details already live
// in an admin-owned Secret: the Secret's data is copied into the binding.
package external

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/Jacobbrewer1/stackyard/api/v1alpha1"
	"github.com/Jacobbrewer1/stackyard/internal/deps"
)

// Provider copies class.external's Secret. Reader must read Secrets uncached;
// the manager needs only `get` on that one Secret (config/rbac/examples).
type Provider struct {
	Reader client.Reader
}

var _ deps.Provider = (*Provider)(nil)

func (p *Provider) secret(ctx context.Context, class v1.DependencyClass) (*corev1.Secret, error) {
	e := class.Spec.External
	var s corev1.Secret
	if err := p.Reader.Get(ctx, types.NamespacedName{Namespace: e.SecretNamespace, Name: e.SecretName}, &s); err != nil {
		return nil, deps.Errorf(deps.ReasonDependencyFailed, "reading Secret %s/%s: %v", e.SecretNamespace, e.SecretName, err)
	}
	if len(s.Data) == 0 {
		return nil, deps.Errorf(deps.ReasonDependencyFailed, "Secret %s/%s has no data", e.SecretNamespace, e.SecretName)
	}
	return &s, nil
}

// Preflight checks that the Secret is readable and not empty.
func (p *Provider) Preflight(ctx context.Context, class v1.DependencyClass) error {
	_, err := p.secret(ctx, class)
	return err
}

// Provision copies the Secret's data.
func (p *Provider) Provision(ctx context.Context, req deps.Request) (deps.Binding, error) {
	s, err := p.secret(ctx, req.Class)
	if err != nil {
		return deps.Binding{}, err
	}
	data := make(map[string][]byte, len(s.Data))
	for k, v := range s.Data {
		data[k] = append([]byte(nil), v...)
	}
	return deps.Binding{Ready: true, Data: data}, nil
}

// Deprovision does nothing: the Secret is not ours, and the copy goes with the namespace.
func (p *Provider) Deprovision(context.Context, deps.Request) error { return nil }

// Existing is empty: nothing is created outside the environment namespace.
func (p *Provider) Existing(context.Context, deps.Request) ([]string, error) { return nil, nil }

// Egress allows TCP to each CIDR and port list on the class.
func (p *Provider) Egress(class v1.DependencyClass) []networkingv1.NetworkPolicyEgressRule {
	var rules []networkingv1.NetworkPolicyEgressRule
	for _, e := range class.Spec.External.Egress {
		r := networkingv1.NetworkPolicyEgressRule{To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: e.CIDR}}}}
		for _, port := range e.Ports {
			r.Ports = append(r.Ports, networkingv1.NetworkPolicyPort{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(port))})
		}
		rules = append(rules, r)
	}
	return rules
}
