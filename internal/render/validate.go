package render

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// AllowedKinds is the explicit allowlist of "apiVersion/Kind". Everything
// else, including every cluster-scoped kind, is rejected, except the RBAC kinds
// of rbacKinds that a ChartPolicy allows. config/rbac/env-apply-clusterrole.yaml
// must grant exactly these.
var AllowedKinds = map[string]bool{
	"apps/v1/Deployment":                     true,
	"apps/v1/StatefulSet":                    true,
	"v1/Service":                             true,
	"v1/ConfigMap":                           true,
	"v1/Secret":                              true,
	"v1/PersistentVolumeClaim":               true,
	"batch/v1/Job":                           true,
	"batch/v1/CronJob":                       true,
	"policy/v1/PodDisruptionBudget":          true,
	"autoscaling/v2/HorizontalPodAutoscaler": true,
}

// rbacKinds are the kinds a ChartPolicy can allow, by "apiVersion/Kind".
var rbacKinds = map[string]string{
	"v1/ServiceAccount":                               "ServiceAccount",
	"rbac.authorization.k8s.io/v1/Role":               "Role",
	"rbac.authorization.k8s.io/v1/RoleBinding":        "RoleBinding",
	"rbac.authorization.k8s.io/v1/ClusterRole":        "ClusterRole",
	"rbac.authorization.k8s.io/v1/ClusterRoleBinding": "ClusterRoleBinding",
}

// reservedRoleBindings and reservedClusterSuffixes are the names the manager
// uses for the apply identity's own grants; a chart may not take them over.
var (
	reservedRoleBindings    = []string{"stackyard-apply", "stackyard-sa", "stackyard-rbac", "stackyard-ceiling"}
	reservedClusterSuffixes = []string{"ceiling", "rbac-writer"}
)

const aggregatePrefix = "rbac.authorization.k8s.io/aggregate-to-"

// podSpecPath locates the PodSpec in the kinds that carry one.
var podSpecPath = map[string][]string{
	"apps/v1/Deployment":  {"spec", "template", "spec"},
	"apps/v1/StatefulSet": {"spec", "template", "spec"},
	"batch/v1/Job":        {"spec", "template", "spec"},
	"batch/v1/CronJob":    {"spec", "jobTemplate", "spec", "template", "spec"},
}

// applyServiceAccount is the ServiceAccount stackyard applies as; charts must
// not run pods under it (keep in sync with internal/apply.ApplyServiceAccount).
const applyServiceAccount = "stackyard-apply"

var pinnedRE = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)

// Violation is one guardrail an object broke. Rule is a stable identifier,
// Detail a sentence for the team that owns the chart.
type Violation struct {
	Rule   string
	Kind   string // group/version/Kind
	Name   string
	Detail string
}

func (v Violation) String() string { return fmt.Sprintf("%s %q: %s", v.Kind, v.Name, v.Detail) }

// validate returns every guardrail violation in o and defaults an empty
// metadata.namespace to ns.
func validate(o *unstructured.Unstructured, in Input) []Violation {
	ns := in.Namespace
	gvk := o.GroupVersionKind()
	key := gvk.Version + "/" + gvk.Kind
	if gvk.Group != "" {
		key = gvk.Group + "/" + key
	}
	var v []Violation
	add := func(rule, format string, a ...any) {
		v = append(v, Violation{Rule: rule, Kind: key, Name: o.GetName(), Detail: fmt.Sprintf(format, a...)})
	}

	switch {
	case gvk.Kind == "" || gvk.Version == "":
		add("missing-type", "missing apiVersion or kind")
		return v
	case gvk.Kind == "List":
		add("list-kind", "List kinds are not allowed")
		return v
	case o.GetName() == "":
		add("missing-name", "missing metadata.name")
	}
	if _, ok := o.GetAnnotations()["helm.sh/hook"]; ok {
		add("helm-hook", "helm hooks are not allowed")
	}
	rbac, isRBAC := rbacKinds[key]
	switch {
	case isRBAC && !slices.Contains(in.AllowRBAC, rbac):
		add("kind-not-allowed", "%s not allowed for System %s; ask your platform admin to add it to a ChartPolicy", rbac, in.System)
		return v
	case !isRBAC && !AllowedKinds[key]:
		add("kind-not-allowed", "kind is not allowed (not on the allowlist, or cluster-scoped)")
		return v
	}
	if rbac == "ClusterRole" || rbac == "ClusterRoleBinding" {
		o.SetNamespace("") // cluster-scoped; helm tolerates a stray namespace
	} else {
		switch got := o.GetNamespace(); got {
		case "":
			o.SetNamespace(ns)
		case ns:
		default:
			add("namespace", "metadata.namespace %q is not the environment namespace %q", got, ns)
		}
	}
	if isRBAC {
		v = append(v, validateRBAC(o, key, rbac, ns)...)
	}
	switch key {
	case "v1/Service":
		if t, _, _ := unstructured.NestedString(o.Object, "spec", "type"); t != "" && t != string(corev1.ServiceTypeClusterIP) {
			add("service-type", "Service type %q is not allowed (only ClusterIP)", t)
		}
		if ips, _, _ := unstructured.NestedSlice(o.Object, "spec", "externalIPs"); len(ips) > 0 {
			add("service-external-ips", "Service externalIPs are not allowed")
		}
		if _, found, _ := unstructured.NestedString(o.Object, "spec", "loadBalancerIP"); found {
			add("service-load-balancer-ip", "Service loadBalancerIP is not allowed")
		}
	case "v1/Secret":
		if t, _, _ := unstructured.NestedString(o.Object, "type"); t == string(corev1.SecretTypeServiceAccountToken) {
			add("secret-sa-token", "Secrets of type %s are not allowed", corev1.SecretTypeServiceAccountToken)
		}
		if _, ok := o.GetAnnotations()[corev1.ServiceAccountNameKey]; ok {
			add("secret-sa-annotation", "annotation %s is not allowed", corev1.ServiceAccountNameKey)
		}
	case "v1/PersistentVolumeClaim":
		for _, f := range []string{"volumeName", "dataSource", "dataSourceRef"} {
			if _, found, _ := unstructured.NestedFieldNoCopy(o.Object, "spec", f); found {
				add("pvc-field", "PersistentVolumeClaim spec.%s is not allowed", f)
			}
		}
	}
	if path, ok := podSpecPath[key]; ok {
		m, found, err := unstructured.NestedMap(o.Object, path...)
		var ps corev1.PodSpec
		if err == nil && found {
			err = runtime.DefaultUnstructuredConverter.FromUnstructured(m, &ps)
		}
		if err != nil {
			add("pod-spec", "invalid pod spec: %v", err)
		} else {
			v = append(v, validatePodSpec(key, o.GetName(), &ps)...)
		}
	}
	return v
}

func validatePodSpec(kind, name string, ps *corev1.PodSpec) []Violation {
	var v []Violation
	add := func(rule, format string, a ...any) {
		v = append(v, Violation{Rule: rule, Kind: kind, Name: name, Detail: fmt.Sprintf(format, a...)})
	}
	if ps.HostNetwork {
		add("host-network", "hostNetwork is not allowed")
	}
	if ps.HostPID {
		add("host-pid", "hostPID is not allowed")
	}
	if ps.HostIPC {
		add("host-ipc", "hostIPC is not allowed")
	}
	if ps.ServiceAccountName == applyServiceAccount || ps.DeprecatedServiceAccount == applyServiceAccount {
		add("apply-service-account", "pods may not run as the %s ServiceAccount", applyServiceAccount)
	}
	for _, vol := range ps.Volumes {
		if vol.HostPath != nil {
			add("host-path", "hostPath volume %q is not allowed", vol.Name)
		}
		if vol.Projected != nil {
			for _, src := range vol.Projected.Sources {
				if src.ServiceAccountToken != nil {
					add("projected-sa-token", "projected serviceAccountToken volume %q is not allowed", vol.Name)
				}
			}
		}
	}
	var cs []corev1.Container
	cs = append(cs, ps.InitContainers...)
	cs = append(cs, ps.Containers...)
	for _, c := range cs {
		for _, p := range c.Ports {
			if p.HostPort != 0 {
				add("host-port", "container %q uses hostPort %d", c.Name, p.HostPort)
			}
		}
		if !pinnedRE.MatchString(c.Image) {
			add("image-unpinned", "container %q image %q is not pinned by @sha256 digest", c.Name, c.Image)
		}
		if sc := c.SecurityContext; sc != nil {
			if sc.Privileged != nil && *sc.Privileged {
				add("privileged", "container %q is privileged", c.Name)
			}
			if sc.AllowPrivilegeEscalation != nil && *sc.AllowPrivilegeEscalation {
				add("privilege-escalation", "container %q allows privilege escalation", c.Name)
			}
			if sc.Capabilities != nil && len(sc.Capabilities.Add) > 0 {
				add("capabilities", "container %q adds capabilities %v", c.Name, sc.Capabilities.Add)
			}
		}
	}
	return v
}

// validateRBAC applies the ChartPolicy rules (docs/design/chart-policy.md) to
// one RBAC object. How much a Role may grant is not checked here: the apply
// identity's ceiling bounds it when it is applied.
func validateRBAC(o *unstructured.Unstructured, key, kind, ns string) []Violation {
	var v []Violation
	add := func(rule, format string, a ...any) {
		v = append(v, Violation{Rule: rule, Kind: key, Name: o.GetName(), Detail: fmt.Sprintf(format, a...)})
	}
	prefix := ns + "-"
	switch kind {
	case "ServiceAccount":
		if o.GetName() == applyServiceAccount {
			add("apply-service-account", "ServiceAccount may not be named %s", applyServiceAccount)
		}
	case "ClusterRole":
		if !strings.HasPrefix(o.GetName(), prefix) {
			add("cluster-prefix", "name must start with the environment's clusterPrefix %q", prefix)
		}
		if _, found, _ := unstructured.NestedFieldNoCopy(o.Object, "aggregationRule"); found {
			add("aggregation-rule", "aggregationRule is not allowed")
		}
		for k := range o.GetLabels() {
			if strings.HasPrefix(k, aggregatePrefix) {
				add("aggregate-label", "label %s is not allowed: it would add rules to a built-in role", k)
			}
		}
	case "RoleBinding", "ClusterRoleBinding":
		var rb rbacv1.RoleBinding // ClusterRoleBinding has the same roleRef and subjects
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, &rb); err != nil {
			add("rbac-invalid", "invalid %s: %v", kind, err)
			return v
		}
		ref := rb.RoleRef
		clusterRef := ref.Kind == "ClusterRole" && strings.HasPrefix(ref.Name, prefix)
		switch {
		case kind == "RoleBinding" && ref.Kind == "Role":
		case clusterRef:
		case kind == "RoleBinding":
			add("role-ref", "roleRef must be a Role in the environment namespace or a ClusterRole named with the clusterPrefix %q", prefix)
		default:
			add("role-ref", "roleRef must be a ClusterRole named with the clusterPrefix %q", prefix)
		}
		if kind == "RoleBinding" && slices.Contains(reservedRoleBindings, o.GetName()) {
			add("reserved-name", "RoleBinding name %q is reserved", o.GetName())
		}
		if kind == "ClusterRoleBinding" {
			if !strings.HasPrefix(o.GetName(), prefix) {
				add("cluster-prefix", "name must start with the environment's clusterPrefix %q", prefix)
			}
			for _, s := range reservedClusterSuffixes {
				if o.GetName() == prefix+s {
					add("reserved-name", "ClusterRoleBinding name %q is reserved", o.GetName())
				}
			}
		}
		for _, s := range rb.Subjects {
			if s.Kind != "ServiceAccount" || s.Namespace != ns {
				add("subject", "subject %s %q must be a ServiceAccount in the environment namespace %q", s.Kind, s.Name, ns)
			}
		}
	}
	return v
}
